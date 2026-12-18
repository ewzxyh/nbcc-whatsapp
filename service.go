package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type App struct {
	cfg               Config
	client            *http.Client
	store             *Store
	settings          *SettingsStore
	admin             *AdminStore
	audit             *auditLog
	sessions          *sessionStore
	limiter           *attemptLimiter
	status            *runtimeStatus
	errs              *errorLog
	now               func() time.Time
	feed              feedCache
	workMu            sync.Mutex
	monitorRaw        []byte
	monitorTarget     string
	monitorDay        string
	lastHistoryAt     time.Time
	lastHistoryReadAt time.Time
	historyBusy       int // consecutive 409 instance_busy history polls
	// onPollTicker is a test hook, called whenever the worker creates its poll ticker.
	onPollTicker func(time.Duration)
}

// runtimeStatus holds the most recent outcomes shown in the admin status. Only generic codes are stored.
type runtimeStatus struct {
	mu            sync.Mutex
	lastCheckAt   time.Time
	feedErr       string
	sendErr       string
	agendaOmitted []omittedEvent // omissions of the most recent default-window build
	agendaErr     string
}

func (r *runtimeStatus) recordCheck(at time.Time, code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastCheckAt = at
	r.feedErr = code
}

func (r *runtimeStatus) recordSend(code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sendErr = code
}

func (r *runtimeStatus) snapshot() (time.Time, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	code := r.feedErr
	if code == "" {
		code = r.sendErr
	}
	return r.lastCheckAt, code
}

type transientFeedError string

func (e transientFeedError) Error() string { return string(e) }

// Never wrap transport errors: their messages can include the private calendar URL.
func (a *App) fetchFeed(ctx context.Context, feedURL string) ([]byte, error) {
	if feedURL == "" {
		return nil, errors.New("NBCC feed is not configured")
	}
	r, err := http.NewRequestWithContext(ctx, "GET", feedURL, nil)
	if err != nil {
		return nil, errors.New("invalid NBCC feed URL")
	}
	r.Header.Set("Accept", "text/calendar")
	res, err := a.client.Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
			return nil, transientFeedError("NBCC feed timeout")
		}
		return nil, transientFeedError("NBCC feed network error")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		msg := "NBCC feed HTTP " + strconv.Itoa(res.StatusCode)
		switch res.StatusCode {
		case 408, 500, 502, 503, 504:
			if res.Header.Get("Retry-After") == "" {
				return nil, transientFeedError(msg)
			}
		}
		return nil, errors.New(msg)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil {
		return nil, transientFeedError("NBCC feed read interrupted")
	}
	if len(raw) > 8<<20 {
		return nil, errors.New("NBCC feed is too large")
	}
	return raw, nil
}

func (a *App) preview(ctx context.Context, s Settings) (Preview, error) {
	raw, err := a.fetchFeed(ctx, s.NBCCFeedURL)
	if err != nil {
		return Preview{}, err
	}
	var previous map[string]string
	if a.store != nil {
		previous = a.store.activityVersions(deliveryTarget(s, a.settings.key))
	}
	return buildPreview(raw, a.now(), a.settings.key, s.PublicBaseURL, previous)
}

func jsonResponse(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

var uiSecurityHeaders = map[string]string{
	"Content-Security-Policy": "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
	"X-Content-Type-Options":  "nosniff",
	"Referrer-Policy":         "no-referrer",
	"X-Frame-Options":         "DENY",
}

func setUISecurityHeaders(w http.ResponseWriter) {
	for name, value := range uiSecurityHeaders {
		w.Header().Set(name, value)
	}
}

// serveStatic serves one regular file from files. Only regular files are served; there are no directory listings.
func serveStatic(w http.ResponseWriter, r *http.Request, files fs.FS, name, cacheControl string) {
	if !fs.ValidPath(name) {
		http.NotFound(w, r)
		return
	}
	f, err := files.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	content, seekable := f.(io.ReadSeeker)
	if err != nil || info.IsDir() || !seekable {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", cacheControl)
	http.ServeContent(w, r, name, info.ModTime(), content)
}

// ui serves the built public React app from WEB_DIR.
func (a *App) ui() http.Handler {
	files := os.DirFS(a.cfg.WebDir)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setUISecurityHeaders(w)
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" {
			name = "index.html"
		}
		cache := "no-cache"
		if strings.HasPrefix(name, "assets/") {
			cache = "public, max-age=31536000, immutable"
		}
		serveStatic(w, r, files, name, cache)
	})
}

// adminUI serves admin/index.html for /admin and every /admin/... path except /admin/assets/.
func (a *App) adminUI() http.Handler {
	files := os.DirFS(a.cfg.WebDir)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setUISecurityHeaders(w)
		rest := strings.TrimPrefix(r.URL.Path, "/admin")
		if rest == "/assets" || strings.HasPrefix(rest, "/assets/") {
			http.NotFound(w, r)
			return
		}
		serveStatic(w, r, files, "admin/index.html", "no-cache")
	})
}

func isAPIPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/") || p == "/webhooks" || strings.HasPrefix(p, "/webhooks/")
}

func isAdminPath(p string) bool {
	return p == "/admin" || strings.HasPrefix(p, "/admin/")
}

func (a *App) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, 200, map[string]any{"status": "ok", "send_enabled": a.settings.current().SendEnabled})
	})
	mux.HandleFunc("GET /api/agenda", a.agenda)
	mux.HandleFunc("POST /webhooks/grapnel", a.webhook)

	mux.HandleFunc("GET /api/admin/session", a.adminSessionState)
	mux.HandleFunc("POST /api/admin/setup", publicPost(a.setup))
	mux.HandleFunc("POST /api/admin/login", publicPost(a.login))
	mux.HandleFunc("POST /api/admin/logout", a.requireSession(a.logout))
	mux.HandleFunc("POST /api/admin/session/extend", a.requireSession(a.extendSession))
	mux.HandleFunc("GET /api/admin/status", a.requireSession(a.adminStatus))
	mux.HandleFunc("GET /api/admin/settings", a.requireSession(a.getSettings))
	mux.HandleFunc("PUT /api/admin/settings", a.requireSession(a.putSettings))
	mux.HandleFunc("POST /api/admin/settings/test-feed", a.requireSession(a.testFeed))
	mux.HandleFunc("POST /api/admin/settings/test-grapnel", a.requireSession(a.testGrapnel))
	mux.HandleFunc("POST /api/admin/webhook/register", a.requireSession(a.registerWebhookAdmin))
	mux.HandleFunc("GET /api/admin/courses", a.requireSession(a.courses))
	mux.HandleFunc("POST /api/admin/check", a.requireSession(a.adminCheck))
	mux.HandleFunc("GET /api/admin/preview", a.requireSession(a.adminPreview))
	mux.HandleFunc("GET /api/admin/activity", a.requireSession(a.activity))
	mux.HandleFunc("POST /api/admin/account/email", a.requireSession(a.changeEmail))
	mux.HandleFunc("POST /api/admin/password", a.requireSession(a.changePassword))
	mux.HandleFunc("POST /api/admin/sessions/revoke-others", a.requireSession(a.revokeOthers))

	ui := a.ui()
	adminUI := a.adminUI()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/admin") {
			w.Header().Set("Cache-Control", "no-store")
		}
		// Unmatched GET/HEAD requests outside /api and /webhooks go to the static UI; all others keep the mux's 404/405.
		if _, pattern := mux.Handler(r); pattern == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) && !isAPIPath(r.URL.Path) {
			if isAdminPath(r.URL.Path) {
				adminUI.ServeHTTP(w, r)
				return
			}
			ui.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *App) webhook(w http.ResponseWriter, r *http.Request) {
	s := a.settings.current()
	r.Body = http.MaxBytesReader(w, r.Body, 512<<10)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		jsonResponse(w, 413, map[string]string{"error": "payload too large"})
		return
	}
	ts := r.Header.Get("X-Grapnel-Timestamp")
	stamp, err := strconv.ParseInt(ts, 10, 64)
	diff := a.now().Sub(time.Unix(stamp, 0))
	if err != nil || diff > 5*time.Minute || diff < -5*time.Minute {
		jsonResponse(w, 401, map[string]string{"error": "expired signature"})
		return
	}
	// With no secret configured, every signature is refused; an empty HMAC key must never verify.
	if s.WebhookSecret == "" {
		jsonResponse(w, 401, map[string]string{"error": "invalid signature"})
		return
	}
	mac := hmac.New(sha256.New, []byte(s.WebhookSecret))
	mac.Write([]byte(ts + "." + string(body)))
	signature, err := hex.DecodeString(strings.TrimPrefix(r.Header.Get("X-Grapnel-Signature"), "sha256="))
	if !strings.HasPrefix(r.Header.Get("X-Grapnel-Signature"), "sha256=") || err != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		jsonResponse(w, 401, map[string]string{"error": "invalid signature"})
		return
	}
	var event struct {
		ID         string          `json:"id"`
		Event      string          `json:"event"`
		InstanceID string          `json:"instance_id"`
		Message    json.RawMessage `json:"message"`
	}
	if json.Unmarshal(body, &event) != nil || !uuidPattern.MatchString(event.ID) || event.ID != r.Header.Get("X-Grapnel-Event-Id") {
		jsonResponse(w, 400, map[string]string{"error": "invalid webhook event"})
		return
	}
	var msg groupMessage
	if len(event.Message) > 0 && json.Unmarshal(event.Message, &msg) != nil {
		jsonResponse(w, 400, map[string]string{"error": "invalid webhook event"})
		return
	}
	match := event.Event == "whatsapp.group.message.received" && s.GrapnelInstanceID != "" && event.InstanceID == s.GrapnelInstanceID && s.GrapnelGroupJID != "" && msg.ChatID == s.GrapnelGroupJID && msg.IsGroup && msg.FromMe != nil && msg.ID != "" && len(msg.ID) <= 255 && msg.Timestamp >= 0 && msg.Timestamp <= a.now().Add(time.Minute).UnixMilli() && strings.EqualFold(strings.TrimSpace(msg.Text), "#NBCC")
	if match {
		// Persist before acknowledgement. Disabled commands are suppressed, never replayed later.
		if err = a.command(msg, s); err != nil {
			jsonResponse(w, 503, map[string]string{"error": "cannot persist webhook"})
			return
		}
	}
	forwardDM := event.Event == "whatsapp.message.received" &&
		a.cfg.OpenBotWebhookURL != "" && a.cfg.OpenBotWebhookSecret != "" &&
		s.GrapnelInstanceID != "" && event.InstanceID == s.GrapnelInstanceID &&
		!msg.IsGroup && !strings.HasSuffix(strings.ToLower(msg.ChatID), "@g.us") &&
		msg.FromMe != nil && !*msg.FromMe &&
		msg.ChatID != "" && msg.ID != "" && len(msg.ID) <= 255 &&
		msg.Timestamp >= 0 && msg.Timestamp <= a.now().Add(time.Minute).UnixMilli()
	if forwardDM {
		if err = a.forwardDirectMessageToOpenBot(r.Context(), event.ID, event.InstanceID, event.Message); err != nil {
			a.errs.note("openbot forward", err)
			jsonResponse(w, 502, map[string]string{"error": "openbot forward failed"})
			return
		}
		jsonResponse(w, 202, map[string]any{"received": true, "command_matched": false, "openbot_forwarded": true, "send_enabled": s.SendEnabled})
		return
	}
	jsonResponse(w, 202, map[string]any{"received": true, "command_matched": match, "send_enabled": s.SendEnabled})
}

// forwardDirectMessageToOpenBot signs and forwards a verified Grapnel direct-message event to OpenBot.
// Errors are generic and never include the destination URL, secret or raw message content.
func (a *App) forwardDirectMessageToOpenBot(ctx context.Context, eventID, instanceID string, rawMessage json.RawMessage) error {
	u, err := url.Parse(a.cfg.OpenBotWebhookURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return errors.New("invalid OpenBot webhook URL")
	}
	now := a.now().UTC()
	payload := struct {
		Type       string `json:"type"`
		OccurredAt string `json:"occurredAt"`
		Data       struct {
			ID         string          `json:"id"`
			InstanceID string          `json:"instance_id"`
			Message    json.RawMessage `json:"message"`
		} `json:"data"`
	}{
		Type:       "whatsapp.message.received",
		OccurredAt: now.Format(time.RFC3339),
	}
	payload.Data.ID = eventID
	payload.Data.InstanceID = instanceID
	payload.Data.Message = rawMessage
	body, err := json.Marshal(payload)
	if err != nil {
		return errors.New("cannot encode OpenBot webhook payload")
	}
	ts := strconv.FormatInt(now.Unix(), 10)
	deliveryID := "grapnel-" + strings.ToLower(eventID)
	mac := hmac.New(sha256.New, []byte(a.cfg.OpenBotWebhookSecret))
	mac.Write([]byte(ts + "." + deliveryID + "."))
	mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, a.cfg.OpenBotWebhookURL, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid OpenBot webhook request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-openbot-timestamp", ts)
	req.Header.Set("x-openbot-delivery-id", deliveryID)
	req.Header.Set("x-openbot-signature", sig)
	res, err := a.client.Do(req)
	if err != nil {
		return errors.New("OpenBot webhook network error")
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusAccepted {
		return errors.New("OpenBot webhook rejected event")
	}
	return nil
}

// runWorker polls the feed and drains the job queue. The poll ticker is recreated when pollIntervalMinutes changes.
func (a *App) runWorker(ctx context.Context) {
	jobs := time.NewTicker(time.Second)
	defer jobs.Stop()
	interval := a.settings.current().pollInterval()
	poll := time.NewTicker(interval)
	defer func() { poll.Stop() }()
	a.pollTickerCreated(interval)
	var retry <-chan time.Time
	check := func(retrying bool) {
		retry = nil
		if !a.settings.current().feedConfigured() {
			a.status.recordCheck(a.now(), "not_configured")
			return
		}
		changed, queued, err := a.check(ctx)
		if ctx.Err() != nil {
			return
		}
		if _, transient := err.(transientFeedError); transient && !retrying {
			// Keep draining jobs and accepting new settings while waiting for the second GET.
			const delay = 15 * time.Second
			retry = time.After(delay)
			log.Printf("feed check: retry_in=%s reason=%q", delay, err)
			return
		}
		a.errs.note("feed check", err)
		if retrying && err == nil {
			log.Print("feed check: recovered on retry")
		}
		if err == nil && changed {
			log.Printf("feed changed; queued=%t send_enabled=%t", queued, a.settings.current().SendEnabled)
		}
	}
	check(false)
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.settings.changedCh():
			check(false)
			if next := a.settings.current().pollInterval(); next != interval {
				poll.Stop()
				interval = next
				poll = time.NewTicker(interval)
				a.pollTickerCreated(interval)
			}
		case <-retry:
			check(true)
		case <-poll.C:
			if retry == nil {
				check(false)
			}
		case <-jobs.C:
			a.errs.note("schedule", a.schedule(ctx))
			if ran, err := a.pollCommands(ctx); ran {
				a.errs.note("group history", err)
			}
			a.errs.note("queue", a.processPending(ctx))
		}
	}
}

func (a *App) pollTickerCreated(d time.Duration) {
	if a.onPollTicker != nil {
		a.onPollTicker(d)
	}
}
