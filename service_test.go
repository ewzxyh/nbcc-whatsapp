package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"
)

const testEventID = "11111111-1111-4111-8111-111111111111"

func signedWebhook(secret, body string, stamp time.Time) *http.Request {
	r := httptest.NewRequest("POST", "/webhooks/grapnel", strings.NewReader(body))
	ts := strconv.FormatInt(stamp.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "." + body))
	r.Header.Set("X-Grapnel-Timestamp", ts)
	r.Header.Set("X-Grapnel-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("X-Grapnel-Event-Id", testEventID)
	return r
}

func commandBody(group string, fromMe bool) string {
	b, _ := json.Marshal(map[string]any{"id": testEventID, "event": "whatsapp.group.message.received", "instance_id": testInstance, "message": map[string]any{"messageid": "abc", "chatid": group, "text": " #NBCC ", "isGroup": true, "fromMe": fromMe}})
	return string(b)
}

func (h *testHarness) webhook(body string, stamp time.Time) *httptest.ResponseRecorder {
	h.t.Helper()
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, signedWebhook(testSecret, body, stamp))
	return w
}

func TestWebhookDisabledNeverSendsOrReplaysAfterEnable(t *testing.T) {
	h := newHarness(t)
	if w := h.webhook(commandBody(testGroup, false), h.clock.now()); w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	h.settingsPatch(map[string]any{"sendEnabled": true})
	if err := h.app.processPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if posts, _ := h.up.snapshot(); posts != 0 {
		t.Fatal("disabled command was replayed after enabling")
	}
}

func TestWebhookFreshFeedDuplicateAndRestart(t *testing.T) {
	h := newHarness(t)
	h.settingsPatch(map[string]any{"sendEnabled": true})
	for i := 0; i < 2; i++ {
		if w := h.webhook(commandBody(testGroup, false), h.clock.now()); w.Code != 202 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if posts, fetches := h.up.snapshot(); posts != 0 || fetches != 0 {
		t.Fatal("webhook waited for external processing before acknowledgement")
	}
	if err := h.app.processPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if posts, fetches := h.up.snapshot(); posts != 1 || fetches != 1 {
		t.Fatal("command did not fetch/send exactly once", posts, fetches)
	}
	s, err := openStore(h.app.store.path)
	if err != nil {
		t.Fatal(err)
	}
	h.app.store = s
	h.webhook(commandBody(testGroup, false), h.clock.now())
	h.app.processPending(context.Background())
	if posts, _ := h.up.snapshot(); posts != 1 {
		t.Fatal("duplicate after restart")
	}
}

func TestWebhookAuthenticationAndScope(t *testing.T) {
	h := newHarness(t)
	h.settingsPatch(map[string]any{"sendEnabled": true})
	for _, tc := range []struct {
		name, body   string
		stamp        time.Time
		badSignature bool
		want         int
	}{
		{"signature", commandBody(testGroup, false), h.clock.now(), true, 401},
		{"replay", commandBody(testGroup, false), h.clock.now().Add(-6 * time.Minute), false, 401},
		{"other group", commandBody("123456789@g.us", false), h.clock.now(), false, 202},
		{"missing direction", strings.Replace(commandBody(testGroup, false), `"fromMe":false,`, "", 1), h.clock.now(), false, 202},
		{"other text", strings.Replace(commandBody(testGroup, false), "#NBCC", "hello", 1), h.clock.now(), false, 202},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := signedWebhook(testSecret, tc.body, tc.stamp)
			if tc.badSignature {
				r.Header.Set("X-Grapnel-Signature", "sha256=bad")
			}
			w := httptest.NewRecorder()
			h.handler.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
	h.app.processPending(context.Background())
	if posts, _ := h.up.snapshot(); posts != 0 {
		t.Fatal("out-of-scope webhook sent a message")
	}
}

func TestWebhookWithoutConfiguredSecretFailsClosed(t *testing.T) {
	h := newHarness(t)
	h.settingsPatch(map[string]any{"sendEnabled": true, "webhookSecret": nil})
	// Signed with the empty key an attacker could compute once the secret is cleared.
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/webhooks/grapnel", strings.NewReader(commandBody(testGroup, false)))
	ts := strconv.FormatInt(h.clock.now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(""))
	mac.Write([]byte(ts + "." + commandBody(testGroup, false)))
	r.Header.Set("X-Grapnel-Timestamp", ts)
	r.Header.Set("X-Grapnel-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("X-Grapnel-Event-Id", testEventID)
	h.handler.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal("webhook accepted without a configured secret", w.Code)
	}
}

func TestMonitorBaselineChangeAndDisabledGuard(t *testing.T) {
	h := newHarness(t)
	h.settingsPatch(map[string]any{"sendEnabled": true})
	p, err := testPreview([]byte(testICS(testEvent("due", "Lab07 - Due", ";VALUE=DATE:20261014", ""))), h.clock.now())
	if err != nil {
		t.Fatal(err)
	}
	changed, queued, err := h.app.store.observe(p, true, deliveryTarget(h.app.settings.current(), h.app.settings.key), h.clock.now())
	if err != nil || changed || !queued {
		t.Fatal("activation must queue the initial agenda")
	}
	changed, queued, err = h.app.store.observe(p, true, deliveryTarget(h.app.settings.current(), h.app.settings.key), h.clock.now())
	if err != nil || changed || queued {
		t.Fatal("unchanged feed queued a send")
	}
	p.FeedHash = "changed"
	changed, queued, err = h.app.store.observe(p, true, deliveryTarget(h.app.settings.current(), h.app.settings.key), h.clock.now())
	if err != nil || !changed || !queued {
		t.Fatal("change was not queued")
	}
	h.settingsPatch(map[string]any{"sendEnabled": false})
	if err = h.app.processPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if posts, _ := h.up.snapshot(); posts != 0 {
		t.Fatal("send guard failed")
	}
}

func TestRetryUsesExactlyTheSameKeyAndBody(t *testing.T) {
	h := newHarness(t)
	h.settingsPatch(map[string]any{"sendEnabled": true})
	var keys, bodies []string
	h.app.client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		bodies = append(bodies, string(body))
		if len(keys) == 1 {
			return testResponse(503, `{"code":"busy"}`), nil
		}
		return testResponse(202, `{}`), nil
	})
	if err := h.app.store.enqueue("event:test", "fixed message", true, h.clock.now()); err != nil {
		t.Fatal(err)
	}
	h.app.processPending(context.Background())
	h.clock.advance(10 * time.Minute)
	h.app.processPending(context.Background())
	if len(keys) != 2 || keys[0] != keys[1] || bodies[0] != bodies[1] {
		t.Fatal("retry changed idempotency key/body")
	}
}

func TestCorruptStateFailsClosed(t *testing.T) {
	h := newHarness(t)
	if err := writeFileForTest(h.app.store.path, "not JSON"); err != nil {
		t.Fatal(err)
	}
	if _, err := openStore(h.app.store.path); err == nil {
		t.Fatal("corrupt state was accepted")
	}
}

func TestLongAgendaSplitsWithoutLosingContent(t *testing.T) {
	text := strings.Repeat("• Linux I — Lab: due at 23:59.\n", 200) + strings.Repeat("📚", 3000)
	parts := messageParts(text)
	if len(parts) < 2 {
		t.Fatal("long agenda was not split")
	}
	for _, p := range parts {
		if len(utf16.Encode([]rune(p))) > 4096 {
			t.Fatal("WhatsApp text limit exceeded")
		}
	}
	if strings.ReplaceAll(strings.Join(parts, ""), "\n", "") != strings.ReplaceAll(text, "\n", "") {
		t.Fatal("content lost while splitting")
	}
}

func TestEveryMessagePartKeepsAgendaLink(t *testing.T) {
	footer := "\n\n🔗 *Full agenda:* https://nbcc.example.test/\nType *#NBCC* for the latest agenda."
	text := strings.Repeat("• Linux I — Lab: Due at *23:59*.\n", 200) + strings.Repeat("📚", 3000)
	parts := messageParts(text + footer)
	if len(parts) < 2 {
		t.Fatal("long agenda was not split")
	}
	var content strings.Builder
	for _, part := range parts {
		if len(utf16.Encode([]rune(part))) > 4096 || !strings.HasSuffix(part, footer) || strings.Count(part, "https://nbcc.example.test/") != 1 {
			t.Fatal("part exceeded the limit or lost/duplicated its agenda link")
		}
		content.WriteString(strings.TrimSuffix(part, footer))
	}
	if strings.ReplaceAll(content.String(), "\n", "") != strings.ReplaceAll(text, "\n", "") {
		t.Fatal("content lost while repeating the link")
	}
	limit := 4096 - len(utf16.Encode([]rune(footer)))
	if len(messageParts(strings.Repeat("x", limit)+footer)) != 1 || len(messageParts(strings.Repeat("x", limit+1)+footer)) != 2 {
		t.Fatal("footer was not included in the message length budget")
	}
	if len(messageParts("body"+agendaLinkLabel+strings.Repeat("x", 4096))) != 0 {
		t.Fatal("oversized footer was accepted")
	}
}

func TestPreviewKeepsLinkForActivitiesAndEmptyAgenda(t *testing.T) {
	h := newHarness(t)
	for _, event := range []string{testEvent("lab", "Lab - Due", ";VALUE=DATE:20261014", ""), testEvent("campus", "Campus", ";VALUE=DATE:20261014", "")} {
		h.up.feed = testICS(event)
		p, err := h.app.preview(context.Background(), h.app.settings.current())
		if err != nil || !strings.HasSuffix(p.Text, "\n\n🔗 *Full agenda:* https://nbcc.example.test/\nType *#NBCC* for the latest agenda.") {
			t.Fatal("preview is missing the configured public link", err, p.Text)
		}
	}
}

func TestRetryDoesNotResendAcceptedParts(t *testing.T) {
	h := newHarness(t)
	h.settingsPatch(map[string]any{"sendEnabled": true})
	var keys []string
	h.app.client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if len(keys) == 2 {
			return testResponse(503, `{}`), nil
		}
		return testResponse(202, `{}`), nil
	})
	h.app.store.enqueue("event:long", strings.Repeat("a", 5000), true, h.clock.now())
	h.app.processPending(context.Background())
	h.clock.advance(10 * time.Minute)
	h.app.processPending(context.Background())
	if len(keys) != 3 || keys[0] == keys[1] || keys[1] != keys[2] {
		t.Fatal("accepted message part was resent or retry key changed", keys)
	}
}

// pollTickerEvents records every ticker the worker creates.
func runWorkerWithTickerLog(t *testing.T, h *testHarness) <-chan time.Duration {
	t.Helper()
	events := make(chan time.Duration, 16)
	h.app.onPollTicker = func(d time.Duration) { events <- d }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.app.runWorker(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return events
}

func expectTicker(t *testing.T, events <-chan time.Duration, want time.Duration) {
	t.Helper()
	select {
	case got := <-events:
		if got != want {
			t.Fatalf("ticker interval %s, want %s", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no ticker created; wanted %s", want)
	}
}

func TestWorkerRecreatesPollTickerWhenIntervalChanges(t *testing.T) {
	h := newHarness(t)
	events := runWorkerWithTickerLog(t, h)
	expectTicker(t, events, 5*time.Minute)
	// A change that does not touch the interval must not recreate the ticker.
	h.settingsPatch(map[string]any{"agendaCacheMinutes": 30})
	h.settingsPatch(map[string]any{"pollIntervalMinutes": 2})
	expectTicker(t, events, 2*time.Minute)
	h.settingsPatch(map[string]any{"pollIntervalMinutes": 7})
	expectTicker(t, events, 7*time.Minute)
}

func (h *testHarness) workerOutcome(source string) (string, bool) {
	h.app.errs.mu.Lock()
	defer h.app.errs.mu.Unlock()
	msg, ran := h.app.errs.last[source]
	return msg, ran
}

func TestMonitorFeedRetry(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		recover, retry bool
	}{
		{"timeout then success", 0, true, true},
		{"persistent timeout", 0, false, true},
		{"connection dropped", -1, true, true},
		{"temporary outage", 503, true, true},
		{"service asks to wait", 503, false, false},
		{"invalid access", 403, false, false},
		{"upstream backoff", 429, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t)
				var calls atomic.Int32
				h.app.client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
					if calls.Add(1) > 1 && tc.recover {
						return h.up.RoundTrip(r)
					}
					if tc.status == 0 {
						return nil, context.DeadlineExceeded
					}
					if tc.status == -1 {
						return nil, io.EOF
					}
					res := testResponse(tc.status, "unavailable")
					if tc.status == 503 && !tc.retry {
						res.Header.Set("Retry-After", "120")
					}
					return res, nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go h.app.runWorker(ctx)
				synctest.Wait()
				time.Sleep(14 * time.Second)
				synctest.Wait()
				if msg, reported := h.workerOutcome("feed check"); calls.Load() != 1 || reported == tc.retry {
					t.Fatalf("before retry: calls=%d reported=%t error=%q", calls.Load(), reported, msg)
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				want := int32(1)
				if tc.retry {
					want++
				}
				msg, checked := h.workerOutcome("feed check")
				if calls.Load() != want || !checked || (msg == "") != tc.recover {
					t.Fatalf("after retry: calls=%d checked=%t error=%q", calls.Load(), checked, msg)
				}
				_, code := h.app.status.snapshot()
				if (code == "") != tc.recover || (len(h.app.monitorRaw) > 0) != tc.recover {
					t.Fatal("check status or saved agenda disagrees with actual recovery")
				}
				if tc.status == 0 && !tc.recover && msg != "NBCC feed timeout" {
					t.Fatal("timeout should be distinguishable from other network failures")
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if calls.Load() != want || strings.Contains(h.logs.String(), "SENTINEL") {
					t.Fatal("unbounded retries or secret in log")
				}
			})
		})
	}
}

func TestMonitorSettingsChangeReplacesRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.up.feedFail = true
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go h.app.runWorker(ctx)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if _, ran := h.workerOutcome("queue"); !ran {
			t.Fatal("the retry wait blocked the queue")
		}
		h.up.mu.Lock()
		h.up.feedFail = false
		h.up.mu.Unlock()
		h.settingsPatch(map[string]any{"pollIntervalMinutes": 15})
		synctest.Wait()
		if _, hits := h.up.snapshot(); hits != 2 || len(h.app.monitorRaw) == 0 {
			t.Fatal("settings change should refresh immediately")
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if posts, hits := h.up.snapshot(); hits != 2 || posts != 0 {
			t.Fatalf("obsolete retry ran: hits=%d posts=%d", hits, posts)
		}
	})
}

const uiContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func checkUIHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	for name, want := range map[string]string{"Content-Security-Policy": uiContentSecurityPolicy, "X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY"} {
		if got := w.Header().Get(name); got != want {
			t.Fatalf("%s = %q on %d response", name, got, w.Code)
		}
	}
}

func uiGet(h *testHarness, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, httptest.NewRequest("GET", target, nil))
	return w
}

func TestStaticUIServesBuildWithSecurityHeaders(t *testing.T) {
	h := newHarness(t)
	for _, target := range []string{"/", "/index.html"} {
		w := uiGet(h, target)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "Sample UI") || w.Header().Get("Cache-Control") != "no-cache" {
			t.Fatal(target, w.Code, w.Header())
		}
		checkUIHeaders(t, w)
	}
	w := uiGet(h, "/assets/app-1a2b.js")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatal(w.Code, w.Header())
	}
	checkUIHeaders(t, w)
	w = uiGet(h, "/favicon.ico")
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
	checkUIHeaders(t, w)
}

func TestStaticUIRejectsTraversalDirectoriesAndAPIPaths(t *testing.T) {
	h := newHarness(t)
	for _, target := range []string{"/../main.go", "/%2e%2e/main.go", "/..%2fmain.go", "/assets/../index.html", "/assets/", "/assets", "/index.html/", "/.env", "/api/nope", "/api", "/webhooks/nope"} {
		if w := uiGet(h, target); w.Code != 404 {
			t.Fatal(target, w.Code, w.Body.String())
		}
	}
}

func TestAdminStaticServesIndexAndKeepsAssetsAndAPIOut(t *testing.T) {
	h := newHarness(t)
	for _, target := range []string{"/admin", "/admin/", "/admin/entrar", "/admin/settings/x"} {
		w := uiGet(h, target)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "Sample Admin") || w.Header().Get("Cache-Control") != "no-cache" {
			t.Fatal(target, w.Code, w.Header())
		}
		checkUIHeaders(t, w)
	}
	for _, target := range []string{"/admin/assets/app-1a2b.js", "/admin/assets", "/admin/assets/"} {
		if w := uiGet(h, target); w.Code != 404 || strings.Contains(w.Body.String(), "Sample Admin") {
			t.Fatal(target, w.Code)
		}
	}
	for _, target := range []string{"/api/admin/nope", "/api/admin"} {
		w := uiGet(h, target)
		if w.Code != 404 || strings.Contains(w.Body.String(), "Sample Admin") {
			t.Fatal(target, w.Code, w.Body.String())
		}
	}
	if w := uiGet(h, "/api/admin/session"); !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("admin API must answer as JSON, never static", w.Header())
	}
}

func TestAdminStaticMissingIndexIsNotFound(t *testing.T) {
	h := newHarnessWeb(t, true, false)
	if w := uiGet(h, "/admin"); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if w := uiGet(h, "/"); w.Code != 200 {
		t.Fatal("public UI must still serve", w.Code)
	}
}

func TestRemovedAndRoutedEndpoints(t *testing.T) {
	h := newHarness(t)
	for target, want := range map[string]int{"/webhooks/grapnel": 405, "/healthz": 200, "/api/preview": 404, "/api/group": 404, "/api/admin/preview": 401} {
		if w := uiGet(h, target); w.Code != want {
			t.Fatal("GET", target, w.Code, w.Body.String())
		}
	}
	for _, target := range []string{"/api/check", "/api/preview", "/api/group"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", target, nil)
		r.Header.Set("Authorization", "Bearer "+testSecret)
		h.handler.ServeHTTP(w, r)
		if w.Code != 404 {
			t.Fatal("POST", target, w.Code)
		}
	}
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, httptest.NewRequest("POST", "/api/admin/check", nil))
	if w.Code != 401 || errorCode(t, w) != "unauthenticated" {
		t.Fatal("POST /api/admin/check without session", w.Code, w.Body.String())
	}
	if w := uiGet(h, "/healthz"); !strings.Contains(w.Body.String(), `"send_enabled":false`) {
		t.Fatal(w.Body.String())
	}
}

func TestMissingIndexReturnsPlain404AndAPIStillWorks(t *testing.T) {
	h := newHarnessWeb(t, false, false)
	w := uiGet(h, "/")
	if w.Code != 404 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") || w.Body.String() != "404 page not found\n" {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}
	if w := uiGet(h, "/healthz"); w.Code != 200 {
		t.Fatal("healthz", w.Code)
	}
}

func TestCourseInstructorsParsing(t *testing.T) {
	got, err := parseCourseInstructors(" Sample I = Sample Instructor ; Sample II=Second Sample Instructor;")
	if err != nil || len(got) != 2 || got["Sample I"] != "Sample Instructor" || got["Sample II"] != "Second Sample Instructor" {
		t.Fatal(got, err)
	}
	if got, err := parseCourseInstructors(""); err != nil || len(got) != 0 {
		t.Fatal("empty setting must be accepted", got, err)
	}
	for _, bad := range []string{"Sample I", "=Sample Instructor", "Sample I=", "Sample I=Sample Instructor;Sample I=Other Instructor", "Sample I=Sample Instructor;;Sample II"} {
		_, err := parseCourseInstructors(bad)
		if err == nil {
			t.Fatal("malformed setting accepted:", bad)
		}
		if strings.Contains(err.Error(), "Sample") {
			t.Fatal("error message echoes configuration:", err)
		}
	}
}

func TestLoadConfigDefaultsAndInfrastructureOverrides(t *testing.T) {
	t.Setenv("LISTEN_ADDR", "")
	t.Setenv("STATE_PATH", "")
	t.Setenv("WEB_DIR", "")
	c := loadConfig()
	if c.ListenAddr != ":8080" || c.StatePath != "data/state.json" || c.WebDir != "web/dist" {
		t.Fatal("defaults", c)
	}
	t.Setenv("WEB_DIR", "/srv/sample-ui")
	t.Setenv("STATE_PATH", "/srv/sample-data/state.json")
	t.Setenv("LISTEN_ADDR", "127.0.0.1:18080")
	t.Setenv("OPENBOT_WEBHOOK_URL", " https://signal.openbot.run/v1/webhooks/sample ")
	t.Setenv("OPENBOT_WEBHOOK_SECRET", " SENTINEL-openbot-secret ")
	c = loadConfig()
	if c.WebDir != "/srv/sample-ui" || c.StatePath != "/srv/sample-data/state.json" || c.ListenAddr != "127.0.0.1:18080" || c.OpenBotWebhookURL != "https://signal.openbot.run/v1/webhooks/sample" || c.OpenBotWebhookSecret != "SENTINEL-openbot-secret" {
		t.Fatal("overrides", c)
	}
}

func directMessageBody(chatID string, fromMe, isGroup bool, text string) string {
	b, _ := json.Marshal(map[string]any{
		"id":          testEventID,
		"event":       "whatsapp.message.received",
		"instance_id": testInstance,
		"message": map[string]any{
			"messageid":        "msg-dm-1",
			"chatid":           chatID,
			"sender":           chatID,
			"senderName":       "Clinica Teste",
			"text":             text,
			"isGroup":          isGroup,
			"fromMe":           fromMe,
			"messageType":      "text",
			"messageTimestamp": 1760400000000,
		},
	})
	return string(b)
}

func TestWebhookForwardsDirectMessageToOpenBot(t *testing.T) {
	h := newHarness(t)
	openbotURL := "https://signal.openbot.run/v1/webhooks/sample-ewz"
	openbotSecret := "SENTINEL-openbot-webhook-secret-0123456789"
	h.app.cfg.OpenBotWebhookURL = openbotURL
	h.app.cfg.OpenBotWebhookSecret = openbotSecret

	var gotReq *http.Request
	var gotBody []byte
	h.up.hook = func(r *http.Request) (*http.Response, bool) {
		if r.URL.String() != openbotURL {
			return nil, false
		}
		gotReq = r.Clone(context.Background())
		gotBody, _ = io.ReadAll(r.Body)
		return testResponse(202, `{"ok":true}`), true
	}

	w := h.webhook(directMessageBody("5562982373455@s.whatsapp.net", false, false, "Oi, quero saber mais"), h.clock.now())
	if w.Code != 202 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"openbot_forwarded":true`) {
		t.Fatalf("unexpected response body: %s", w.Body.String())
	}
	if gotReq == nil {
		t.Fatal("expected request to OpenBot webhook")
	}
	ts := gotReq.Header.Get("x-openbot-timestamp")
	did := gotReq.Header.Get("x-openbot-delivery-id")
	sig := gotReq.Header.Get("x-openbot-signature")
	if ts != strconv.FormatInt(h.clock.now().UTC().Unix(), 10) || did != "grapnel-"+testEventID {
		t.Fatalf("headers mismatch ts=%q did=%q", ts, did)
	}
	mac := hmac.New(sha256.New, []byte(openbotSecret))
	mac.Write([]byte(ts + "." + did + "."))
	mac.Write(gotBody)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if sig != wantSig {
		t.Fatalf("signature mismatch got=%q want=%q", sig, wantSig)
	}
	var forwarded struct {
		Type       string `json:"type"`
		OccurredAt string `json:"occurredAt"`
		Data       struct {
			ID         string         `json:"id"`
			InstanceID string         `json:"instance_id"`
			Message    map[string]any `json:"message"`
		} `json:"data"`
	}
	if err := json.Unmarshal(gotBody, &forwarded); err != nil {
		t.Fatal(err)
	}
	if forwarded.Type != "whatsapp.message.received" || forwarded.Data.ID != testEventID || forwarded.Data.InstanceID != testInstance {
		t.Fatalf("unexpected envelope: %+v", forwarded)
	}
	if forwarded.Data.Message["chatid"] != "5562982373455@s.whatsapp.net" || forwarded.Data.Message["text"] != "Oi, quero saber mais" || forwarded.Data.Message["senderName"] != "Clinica Teste" {
		t.Fatalf("message fields not preserved: %+v", forwarded.Data.Message)
	}
}

func TestWebhookDirectMessageFiltersAndErrors(t *testing.T) {
	openbotURL := "https://signal.openbot.run/v1/webhooks/sample-ewz"
	openbotSecret := "SENTINEL-openbot-webhook-secret-0123456789"

	t.Run("ignores fromMe, group, wrong instance and unconfigured", func(t *testing.T) {
		h := newHarness(t)
		h.app.cfg.OpenBotWebhookURL = openbotURL
		h.app.cfg.OpenBotWebhookSecret = openbotSecret
		hits := 0
		h.up.hook = func(r *http.Request) (*http.Response, bool) {
			if r.URL.String() == openbotURL {
				hits++
				return testResponse(202, `{}`), true
			}
			return nil, false
		}
		cases := []string{
			directMessageBody("5562982373455@s.whatsapp.net", true, false, "minha msg"),
			directMessageBody(testGroup, false, true, "grupo"),
			directMessageBody(testGroup, false, false, "chatid de grupo"),
			strings.Replace(directMessageBody("5562982373455@s.whatsapp.net", false, false, "oi"), testInstance, "99999999-2222-4333-8444-555555555555", 1),
			commandBody(testGroup, false),
		}
		for _, body := range cases {
			if w := h.webhook(body, h.clock.now()); w.Code != 202 {
				t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
			}
		}
		h.app.cfg.OpenBotWebhookSecret = ""
		if w := h.webhook(directMessageBody("5562982373455@s.whatsapp.net", false, false, "sem segredo"), h.clock.now()); w.Code != 202 {
			t.Fatalf("expected 202 when unconfigured, got %d", w.Code)
		}
		if hits != 0 {
			t.Fatalf("expected 0 forwards, got %d", hits)
		}
	})

	t.Run("returns 502 on openbot error without leaking secret", func(t *testing.T) {
		h := newHarness(t)
		h.app.cfg.OpenBotWebhookURL = openbotURL
		h.app.cfg.OpenBotWebhookSecret = openbotSecret
		h.up.hook = func(r *http.Request) (*http.Response, bool) {
			if r.URL.String() == openbotURL {
				return testResponse(503, `{"error":"busy"}`), true
			}
			return nil, false
		}
		w := h.webhook(directMessageBody("5562982373455@s.whatsapp.net", false, false, "oi"), h.clock.now())
		if w.Code != 502 {
			t.Fatalf("expected 502, got %d: %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), openbotSecret) || strings.Contains(w.Body.String(), openbotURL) {
			t.Fatalf("leaked secret or url in response: %s", w.Body.String())
		}
	})
}
