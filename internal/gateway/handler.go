// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/lhns/kube-webtop-workspaces/api/v1alpha1"
	"github.com/lhns/kube-webtop-workspaces/internal/config"
	"github.com/lhns/kube-webtop-workspaces/internal/names"
)

// +kubebuilder:rbac:groups=webtop.lhns.github.io,resources=desktops,verbs=get;list;watch;create;patch

const (
	reservedPrefix = "/.webtop"
	wakePath       = reservedPrefix + "/wake"
	logoutPath     = reservedPrefix + "/logout"
	restartPath    = reservedPrefix + "/restart"
	stopPath       = reservedPrefix + "/stop"
	pingInterval   = 15 * time.Second
	// wakeCookie marks "the user clicked Wake" for a minute; it is path-scoped to the desktop.
	wakeCookie       = "webtop_wake"
	wakeCookieMaxAge = 60
	// restartGrace is how long after a Restart the boot page stands in for the error page: the
	// status still shows the old pod's error until the controller has rolled it out.
	restartGrace = 30 * time.Second
)

// Options configure a Handler.
type Options struct {
	Config    config.Gateway
	Namespace string
	Store     Store
	Hub       *Hub
	Metrics   *Metrics
	Log       logr.Logger
	// Transport reaches desktop targets, for the proxy and the agent client; nil builds one for in-cluster targets.
	Transport http.RoundTripper
	// PingInterval overrides the SSE keep-alive period (tests).
	PingInterval time.Duration
	// Agent opens apps in a desktop; nil uses the HTTP client for the agent port (names.AgentPort).
	Agent AppOpener
}

// Handler is the gateway's HTTP handler.
type Handler struct {
	cfg     config.Gateway
	ns      string
	store   Store
	hub     *Hub
	m       *Metrics
	log     logr.Logger
	trusted []*net.IPNet
	secure  bool
	ping    time.Duration
	now     func() time.Time // time.Now; tests replace it
	proxy   *httputil.ReverseProxy
	agent   AppOpener
	// dropHeaders never reach a desktop (stripCredentials).
	dropHeaders []string
	// touched is when a Touch was last attempted per desktop, so a cache that lags behind
	// the patch does not repeat it on every request.
	touched sync.Map
}

type ctxKey struct{}

// proxyTarget travels in the request context to the ReverseProxy's Rewrite.
type proxyTarget struct {
	url     *url.URL
	path    string // path to send upstream
	rawPath string
	prefix  string // X-Forwarded-Prefix, empty if none
	trusted bool   // peer is a configured trusted proxy: its X-Forwarded-* are kept
	failed  bool   // set by proxyError
	inject  bool   // top-level page load: the response may get the reload script
}

// route is the resolved request path.
type route struct {
	name     string // desktop name
	base     string // "" or "/u/<escaped user>"
	rest     string // decoded path below base, "/"-rooted
	restEsc  string
	prefixed bool
	owner    bool // the caller owns the desktop (not an admin looking at another's)
}

func NewHandler(o Options) (*Handler, error) {
	if o.Store == nil || o.Metrics == nil {
		return nil, errors.New("gateway: store and metrics are required")
	}
	h := &Handler{
		cfg: o.Config, ns: o.Namespace, store: o.Store, hub: o.Hub, m: o.Metrics, log: o.Log,
		secure: o.Config.CookieSecure == nil || *o.Config.CookieSecure,
		ping:   o.PingInterval,
		now:    time.Now,
		agent:  o.Agent,
		dropHeaders: append([]string{"Authorization", "Proxy-Authorization",
			o.Config.UserHeader, o.Config.GroupsHeader, o.Config.DisplayNameHeader}, o.Config.DropHeaders...),
	}
	if h.ping <= 0 {
		h.ping = pingInterval
	}
	if h.hub == nil {
		h.hub = NewHub()
	}
	for _, c := range o.Config.TrustedProxyCIDRs {
		_, n, err := net.ParseCIDR(strings.TrimSpace(c))
		if err != nil {
			return nil, fmt.Errorf("gateway.trustedProxyCIDRs: %w", err)
		}
		h.trusted = append(h.trusted, n)
	}
	rt := o.Transport
	if rt == nil {
		rt = &http.Transport{
			// In-cluster targets: never go through HTTP(S)_PROXY from the environment.
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
		}
	}
	if h.agent == nil {
		h.agent = newAgentClient(rt)
	}
	h.proxy = &httputil.ReverseProxy{
		Rewrite:        h.rewrite,
		Transport:      rt,
		FlushInterval:  -1,
		ModifyResponse: h.modifyResponse,
		ErrorHandler:   h.proxyError,
	}
	return h, nil
}

func (h *Handler) rewrite(pr *httputil.ProxyRequest) {
	t := pr.In.Context().Value(ctxKey{}).(*proxyTarget)
	pr.Out.URL.Path = t.path
	pr.Out.URL.RawPath = t.rawPath
	pr.SetURL(t.url)
	// Keep the external Host: Selkies rejects websocket upgrades whose Origin does not match it.
	pr.Out.Host = pr.In.Host
	pr.SetXForwarded()
	if t.trusted {
		// Behind our trusted proxy the external scheme/host/client are in its headers.
		if v := pr.In.Header.Get("X-Forwarded-Proto"); v != "" {
			pr.Out.Header.Set("X-Forwarded-Proto", v)
		}
		if v := pr.In.Header.Get("X-Forwarded-Host"); v != "" {
			pr.Out.Header.Set("X-Forwarded-Host", v)
		}
		if v := pr.In.Header.Values("X-Forwarded-For"); len(v) > 0 {
			pr.Out.Header.Set("X-Forwarded-For", strings.Join(v, ", ")+", "+pr.Out.Header.Get("X-Forwarded-For"))
		}
	}
	if t.inject {
		// An uncompressed page can be rewritten. The Transport asks for gzip on its own and
		// decodes it, so the hop to the desktop stays compressed.
		pr.Out.Header.Del("Accept-Encoding")
	}
	h.stripCredentials(pr.Out.Header)
	pr.Out.Header.Del("X-Forwarded-Prefix")
	if t.prefix != "" {
		pr.Out.Header.Set("X-Forwarded-Prefix", t.prefix)
	}
}

// stripCredentials keeps from the desktop what would let it act as the caller elsewhere
// (docs/contract.md, 7.3).
func (h *Handler) stripCredentials(hd http.Header) {
	for _, k := range h.dropHeaders {
		hd.Del(k)
	}
	var keep []string
	for _, c := range (&http.Request{Header: hd}).Cookies() {
		if slices.Contains(h.cfg.ForwardCookies, c.Name) {
			keep = append(keep, c.String())
		}
	}
	hd.Del("Cookie")
	if len(keep) > 0 {
		hd.Set("Cookie", strings.Join(keep, "; "))
	}
}

func (h *Handler) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	h.log.V(1).Info("proxy error", "path", r.URL.Path, "error", err.Error())
	r.Context().Value(ctxKey{}).(*proxyTarget).failed = true
	h.errorPage(w, http.StatusBadGateway, "Desktop unreachable", "The desktop did not answer. Try again in a moment.", outError)
}

func (h *Handler) count(outcome string) { h.m.Requests.WithLabelValues(outcome).Inc() }

func (h *Handler) errorPage(w http.ResponseWriter, status int, title, msg, outcome string) {
	h.count(outcome)
	writePage(w, status, "error", pageData{Title: title, Message: msg})
}

func (h *Handler) peerTrusted(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range h.trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (h *Handler) groups(r *http.Request) map[string]bool {
	out := map[string]bool{}
	v := r.Header.Get(h.cfg.GroupsHeader)
	if v == "" {
		return out
	}
	parts := []string{v}
	if h.cfg.GroupsSeparator != "" {
		parts = strings.Split(v, h.cfg.GroupsSeparator)
	}
	for _, g := range parts {
		if g = strings.TrimSpace(g); g != "" {
			out[g] = true
		}
	}
	return out
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	trustedPeer := len(h.trusted) > 0 && h.peerTrusted(r)
	if len(h.trusted) > 0 && !trustedPeer {
		h.errorPage(w, http.StatusForbidden, "Forbidden", "This address may not use the gateway.", outDenied)
		return
	}
	user := strings.TrimSpace(r.Header.Get(h.cfg.UserHeader))
	if user == "" {
		h.errorPage(w, http.StatusUnauthorized, "Sign-in required", "No user was identified for this request.", outDenied)
		return
	}
	groups := h.groups(r)
	admin := h.cfg.AdminGroup != "" && groups[h.cfg.AdminGroup]
	if g := h.cfg.RequiredGroup; g != "" && !groups[g] && !admin {
		h.errorPage(w, http.StatusForbidden, "No access", "Your account is not allowed to use desktops.", outDenied)
		return
	}

	rt, d, ok := h.resolve(w, r, user, admin)
	if !ok {
		return
	}
	// resolve only lets a non-admin reach their own desktop; an admin may be looking at another's.
	rt.owner = !rt.prefixed || (d != nil && d.Spec.User == user)
	if d != nil && d.Spec.User == user {
		h.touch(r.Context(), d, h.displayName(r))
	}

	// Cleaned, so "/x/../.webtop/start" cannot reach a desktop's own path space either.
	if cleaned := path.Clean("/" + rt.rest); cleaned == reservedPrefix || strings.HasPrefix(cleaned, reservedPrefix+"/") {
		switch cleaned {
		case reservedPrefix + "/events":
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				h.methodNotAllowed(w, http.MethodGet)
				return
			}
			h.serveEvents(w, r, rt, d)
		case reloadPath:
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				h.methodNotAllowed(w, http.MethodGet)
				return
			}
			h.serveReloadScript(w, r)
		case logoutPath:
			if r.Method != http.MethodGet {
				h.methodNotAllowed(w, http.MethodGet)
				return
			}
			h.serveLogout(w, r, rt)
		case pingPath:
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				h.methodNotAllowed(w, http.MethodGet)
				return
			}
			// Passing the forward-auth in front of the gateway is the point: it keeps the session active.
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
		case reservedPrefix + "/start":
			if r.Method != http.MethodPost {
				h.methodNotAllowed(w, http.MethodPost)
				return
			}
			h.serveStart(w, r, rt, d)
		case focusPath:
			if r.Method != http.MethodPost {
				h.methodNotAllowed(w, http.MethodPost)
				return
			}
			h.serveFocus(w, r, d)
		case restartPath, stopPath:
			if r.Method != http.MethodPost {
				h.methodNotAllowed(w, http.MethodPost)
				return
			}
			h.serveRecover(w, r, rt, d, cleaned == restartPath)
		case wakePath:
			if r.Method != http.MethodPost {
				h.methodNotAllowed(w, http.MethodPost)
				return
			}
			h.serveWake(w, r, rt, d)
		default:
			if app, ok := appIconName(cleaned); ok {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					h.methodNotAllowed(w, http.MethodGet)
					return
				}
				h.serveAppIcon(w, r, d, app)
				return
			}
			h.errorPage(w, http.StatusNotFound, "Not found", "There is nothing here.", outNotFound)
		}
		return
	}

	app, isApp, overview := "", false, false
	nav := r.Method == http.MethodGet && IsNavigation(r)
	if nav {
		// Without the slash the path would be proxied to the desktop, which answers 404.
		if rt.rest+"/" == appPrefix {
			http.Redirect(w, r, rt.base+appPrefix, http.StatusFound)
			return
		}
		if overview = rt.rest == appPrefix; overview {
			app = appsOverview
		} else {
			app, isApp = appName(path.Clean("/" + rt.rest))
		}
	}
	if isReady(d) && nav {
		// A frozen stream is useless, so show the sleep page. Only navigations: an open stream
		// and the desktop's APIs are proxied as always.
		switch woken := hasWakeCookie(r); {
		case d.Status.Asleep && !woken:
			h.asleepPage(w, rt, app)
			return
		case !d.Status.Asleep && woken:
			clearWakeCookie(w, rt, h.secure) // awake again: the next Sleep must show the page
		}
	}
	if isReady(d) {
		if overview {
			h.serveAppsOverview(w, r, rt, d)
			return
		}
		if isApp {
			h.serveApp(w, r, rt, d, app)
			return
		}
		h.serveProxy(w, r, rt, d, trustedPeer)
		return
	}
	h.notRunning(w, r, rt, d, user, app, false)
}

func (h *Handler) methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	h.errorPage(w, http.StatusMethodNotAllowed, "Method not allowed", "This request is not allowed here.", outDenied)
}

// resolve maps the request to a desktop and checks the caller may use it. On failure it has
// written the response. d is nil when the caller's own Desktop does not exist yet.
func (h *Handler) resolve(w http.ResponseWriter, r *http.Request, user string, admin bool) (*route, *v1alpha1.Desktop, bool) {
	own, ownErr := names.Sanitize(user)

	if esc := r.URL.EscapedPath(); strings.HasPrefix(esc, "/u/") {
		segEsc, restEsc := esc[len("/u/"):], ""
		if i := strings.IndexByte(segEsc, '/'); i >= 0 {
			segEsc, restEsc = segEsc[:i], segEsc[i:]
		}
		seg, err := url.PathUnescape(segEsc)
		var name string
		if err == nil {
			name, err = names.Sanitize(seg)
		}
		if err != nil {
			h.errorPage(w, http.StatusBadRequest, "Bad request", "That user name cannot be used.", outDenied)
			return nil, nil, false
		}
		rest, err := url.PathUnescape(restEsc)
		if err != nil {
			h.errorPage(w, http.StatusBadRequest, "Bad request", "That path cannot be used.", outDenied)
			return nil, nil, false
		}
		bare := restEsc == ""
		if bare {
			rest, restEsc = "/", "/"
		}
		rt := &route{name: name, base: "/u/" + segEsc, rest: rest, restEsc: restEsc, prefixed: true}

		d, err := h.store.Get(r.Context(), name)
		switch {
		case apierrors.IsNotFound(err):
			// Do not reveal which desktops exist to callers who may not open them anyway.
			if admin || (ownErr == nil && name == own) {
				h.errorPage(w, http.StatusNotFound, "Not found", "This desktop does not exist.", outNotFound)
			} else {
				h.errorPage(w, http.StatusForbidden, "No access", "You may not open this desktop.", outDenied)
			}
			return nil, nil, false
		case err != nil:
			h.storeError(w, err)
			return nil, nil, false
		}
		if !admin && d.Spec.User != user {
			h.errorPage(w, http.StatusForbidden, "No access", "You may not open this desktop.", outDenied)
			return nil, nil, false
		}
		if bare {
			// "/u/<user>" without the slash: the desktop's relative URLs need it.
			target := rt.base + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, target, http.StatusPermanentRedirect)
			return nil, nil, false
		}
		return rt, d, true
	}

	if ownErr != nil {
		h.errorPage(w, http.StatusBadRequest, "Bad request", "Your user name has no usable characters, so no desktop can be created for it.", outDenied)
		return nil, nil, false
	}
	rt := &route{name: own, rest: r.URL.Path, restEsc: r.URL.EscapedPath()}
	d, err := h.store.Get(r.Context(), own)
	switch {
	case apierrors.IsNotFound(err):
		return rt, nil, true
	case err != nil:
		h.storeError(w, err)
		return nil, nil, false
	}
	if d.Spec.User != user {
		h.collision(w)
		return nil, nil, false
	}
	return rt, d, true
}

func (h *Handler) collision(w http.ResponseWriter) {
	h.errorPage(w, http.StatusConflict, "Conflict", "Another user already owns the desktop name derived from your user name. Contact an administrator.", outDenied)
}

func (h *Handler) storeError(w http.ResponseWriter, err error) {
	h.log.Error(err, "reading Desktop")
	w.Header().Set("Retry-After", "5")
	h.errorPage(w, http.StatusServiceUnavailable, "Unavailable", "The desktop service is temporarily unavailable.", outError)
}

func (h *Handler) serveProxy(w http.ResponseWriter, r *http.Request, rt *route, d *v1alpha1.Desktop, trusted bool) {
	target, err := parseTarget(d.Status.URL)
	if err != nil {
		h.errorPage(w, http.StatusBadGateway, "Desktop unreachable", "The desktop has no valid address.", outError)
		return
	}
	t := &proxyTarget{url: target, path: r.URL.Path, rawPath: r.URL.RawPath, trusted: trusted,
		inject: r.Method == http.MethodGet && IsNavigation(r)}
	if rt.prefixed {
		t.path, t.rawPath, t.prefix = rt.rest, rt.restEsc, rt.base
		if t.rawPath == t.path {
			t.rawPath = ""
		}
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		h.m.Websockets.Inc()
		defer h.m.Websockets.Dec()
	}
	h.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, t)))
	if !t.failed { // proxyError counted it as an error
		h.count(outProxy)
	}
}

func (h *Handler) unavailable(w http.ResponseWriter) {
	h.count(outUnavailable)
	hd := w.Header()
	hd.Set("Cache-Control", "no-store")
	hd.Set("Retry-After", "5")
	hd.Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte("desktop is not running\n"))
}

func (h *Handler) startFailed(w http.ResponseWriter, err error, desktop string) {
	h.log.Error(err, "starting Desktop", "desktop", desktop)
	w.Header().Set("Retry-After", "5")
	h.errorPage(w, http.StatusServiceUnavailable, "Unavailable", "Your desktop could not be started. Try again in a moment.", outError)
}

// notRunning implements the table of docs/contract.md, 7.5. app is the /apps/<name> asked for, or "".
func (h *Handler) notRunning(w http.ResponseWriter, r *http.Request, rt *route, d *v1alpha1.Desktop, user, app string, retried bool) {
	if !IsNavigation(r) {
		h.unavailable(w)
		return
	}
	ctx := r.Context()

	if d == nil {
		d = &v1alpha1.Desktop{
			ObjectMeta: metav1.ObjectMeta{Name: rt.name, Namespace: h.ns},
			Spec:       v1alpha1.DesktopSpec{User: user, PowerState: v1alpha1.PowerOn, DisplayName: h.displayName(r)},
		}
		seen := metav1.NewTime(h.now())
		d.Spec.LastSeen = &seen
		err := h.store.Create(ctx, d)
		switch {
		case err == nil:
			h.m.Starts.WithLabelValues(triggerCreate).Inc()
			h.bootPage(w, rt, d)
		case apierrors.IsAlreadyExists(err) && !retried:
			cur, gerr := h.store.Get(ctx, rt.name)
			if gerr != nil {
				// Not in the cache yet: someone just created it, so it is booting.
				h.bootPage(w, rt, d)
				return
			}
			if cur.Spec.User != user {
				h.collision(w)
				return
			}
			h.notRunning(w, r, rt, cur, user, app, true)
		default:
			h.log.Error(err, "creating Desktop", "desktop", rt.name)
			w.Header().Set("Retry-After", "5")
			h.errorPage(w, http.StatusServiceUnavailable, "Unavailable", "Your desktop could not be created. Try again in a moment.", outError)
		}
		return
	}

	if d.Spec.PowerState != v1alpha1.PowerOn {
		if d.Status.LastStop != nil {
			h.offPage(w, rt, d, app)
			return
		}
		if err := h.store.PowerOn(ctx, d); err != nil {
			h.startFailed(w, err, d.Name)
			return
		}
		h.m.Starts.WithLabelValues(triggerNavigate).Inc()
	}
	if d.Status.Phase == v1alpha1.PhaseError && !h.restarting(d) {
		h.failedPage(w, rt, d)
		return
	}
	h.bootPage(w, rt, d)
}

// restarting is true shortly after the owner pressed Restart on the error page.
func (h *Handler) restarting(d *v1alpha1.Desktop) bool {
	t := d.Spec.RestartRequestedAt
	return t != nil && h.now().Sub(t.Time) < restartGrace
}

func (h *Handler) bootPage(w http.ResponseWriter, rt *route, d *v1alpha1.Desktop) {
	h.count(outBoot)
	writePage(w, http.StatusOK, "boot", pageData{
		Title: "Starting your desktop", Stage: stageText(d.Status.Stage), Progress: d.Status.BootProgress, Restore: restoring(d),
		Message: bootMessage(d), EventsURL: rt.base + reservedPrefix + "/events",
	})
}

// failedPage is the page for phase Error: the reason in plain words and the recovery buttons.
// Nothing the cluster reports (message, pod or node names) reaches it.
func (h *Handler) failedPage(w http.ResponseWriter, rt *route, d *v1alpha1.Desktop) {
	token, err := newCSRFToken()
	if err != nil {
		h.errorPage(w, http.StatusInternalServerError, "Error", "Could not create the page.", outError)
		return
	}
	setCSRFCookie(w, token, h.secure)
	h.count(outFailed)
	writePage(w, http.StatusOK, "failed", pageData{
		Title: "Your desktop couldn't start", Reason: failureWording(d.Status.Stage), CSRF: token,
		CanRecover: recoverable(d), RestartURL: rt.base + restartPath, StopURL: rt.base + stopPath,
		EventsURL: rt.base + reservedPrefix + "/events",
	})
}

// recoverable is true when Restart or Stop can help: a failed pod start. An invalid name or a
// foreign volume (stage Error) needs an administrator.
func recoverable(d *v1alpha1.Desktop) bool {
	return d.Status.Phase == v1alpha1.PhaseError && d.Status.Stage != stageErrorSetup
}

// serveRecover handles Restart and Stop from the error page. A restart request makes the
// controller write the current template and roll the pod out, which also applies a pending
// update (docs/contract.md, 3.2). Outside a recoverable error it does nothing, so a stale
// page cannot reboot a working desktop.
func (h *Handler) serveRecover(w http.ResponseWriter, r *http.Request, rt *route, d *v1alpha1.Desktop, restart bool) {
	if d == nil {
		h.errorPage(w, http.StatusNotFound, "Not found", "This desktop does not exist.", outNotFound)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil || !checkCSRF(r) {
		h.errorPage(w, http.StatusForbidden, "Forbidden", "The request could not be verified. Reload the page and try again.", outDenied)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !recoverable(d) || d.Spec.PowerState != v1alpha1.PowerOn {
		http.Redirect(w, r, rt.base+"/", http.StatusSeeOther)
		return
	}
	if restart {
		if err := h.store.Restart(r.Context(), d, h.now()); err != nil {
			h.log.Error(err, "restarting Desktop", "desktop", d.Name)
			w.Header().Set("Retry-After", "5")
			h.errorPage(w, http.StatusServiceUnavailable, "Unavailable", "Your desktop could not be restarted. Try again in a moment.", outError)
			return
		}
		h.m.Starts.WithLabelValues(triggerRestart).Inc()
		h.count(outRestart)
		http.Redirect(w, r, rt.base+"/", http.StatusSeeOther)
		return
	}
	if err := h.store.PowerOff(r.Context(), d); err != nil {
		h.log.Error(err, "stopping Desktop", "desktop", d.Name)
		w.Header().Set("Retry-After", "5")
		h.errorPage(w, http.StatusServiceUnavailable, "Unavailable", "Your desktop could not be stopped. Try again in a moment.", outError)
		return
	}
	h.count(outStop)
	// The controller records the stop a moment later; a redirect to "/" could meet the old
	// state and start the desktop again, so show the off page now.
	off := d.DeepCopy()
	off.Status.LastStop = &v1alpha1.LastStop{Time: metav1.NewMicroTime(h.now()), Reason: v1alpha1.StopError}
	h.offPage(w, rt, off, "")
}

func (h *Handler) offPage(w http.ResponseWriter, rt *route, d *v1alpha1.Desktop, app string) {
	token, err := newCSRFToken()
	if err != nil {
		h.errorPage(w, http.StatusInternalServerError, "Error", "Could not create the page.", outError)
		return
	}
	setCSRFCookie(w, token, h.secure)
	h.count(outOff)
	data := pageData{
		Title: "Your desktop is off", Reason: stopWording(d.Status.LastStop.Reason),
		StartURL: rt.base + reservedPrefix + "/start", CSRF: token, App: app,
	}
	if t := d.Status.LastStop.Time; !t.IsZero() {
		data.StoppedAt = t.UTC()
	}
	writePage(w, http.StatusOK, "off", data)
}

func (h *Handler) serveStart(w http.ResponseWriter, r *http.Request, rt *route, d *v1alpha1.Desktop) {
	if d == nil {
		h.errorPage(w, http.StatusNotFound, "Not found", "This desktop does not exist.", outNotFound)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil || !checkCSRF(r) {
		h.errorPage(w, http.StatusForbidden, "Forbidden", "The request could not be verified. Reload the page and try again.", outDenied)
		return
	}
	if d.Spec.PowerState != v1alpha1.PowerOn {
		if err := h.store.PowerOn(r.Context(), d); err != nil {
			h.startFailed(w, err, d.Name)
			return
		}
		h.m.Starts.WithLabelValues(triggerButton).Inc()
	}
	h.count(outStart)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, returnTarget(r, rt), http.StatusSeeOther)
}

func (h *Handler) asleepPage(w http.ResponseWriter, rt *route, app string) {
	token, err := newCSRFToken()
	if err != nil {
		h.errorPage(w, http.StatusInternalServerError, "Error", "Could not create the page.", outError)
		return
	}
	setCSRFCookie(w, token, h.secure)
	h.count(outAsleep)
	writePage(w, http.StatusOK, "asleep", pageData{
		Title: "Your desktop is asleep", WakeURL: rt.base + wakePath, CSRF: token, App: app,
	})
}

// serveWake lets the visitor's next navigation through to the sleeping desktop: that opens a new
// session, which makes the desktop thaw it (docs/contract.md, 7.5).
func (h *Handler) serveWake(w http.ResponseWriter, r *http.Request, rt *route, d *v1alpha1.Desktop) {
	if d == nil {
		h.errorPage(w, http.StatusNotFound, "Not found", "This desktop does not exist.", outNotFound)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil || !checkCSRF(r) {
		h.errorPage(w, http.StatusForbidden, "Forbidden", "The request could not be verified. Reload the page and try again.", outDenied)
		return
	}
	h.count(outWake)
	http.SetCookie(w, &http.Cookie{
		Name: wakeCookie, Value: "1", Path: rt.base + "/", MaxAge: wakeCookieMaxAge,
		HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteLaxMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, returnTarget(r, rt), http.StatusSeeOther)
}

// returnTarget is where Start and Wake send the visitor back to.
func returnTarget(r *http.Request, rt *route) string {
	switch app := returnApp(r); app {
	case "":
		return rt.base + "/"
	case appsOverview:
		return rt.base + appPrefix
	default:
		return rt.base + appPrefix + app
	}
}

func hasWakeCookie(r *http.Request) bool {
	c, err := r.Cookie(wakeCookie)
	return err == nil && c.Value != ""
}

func clearWakeCookie(w http.ResponseWriter, rt *route, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name: wakeCookie, Path: rt.base + "/", MaxAge: -1,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
}
