package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MicrosoftStudentChapter/Link-Generator/pkg/mapping"
	router "github.com/MicrosoftStudentChapter/Link-Generator/pkg/router"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	qrcode "github.com/skip2/go-qrcode"
)

// setup starts an in-memory Redis, points the app at it and returns the real router.
func setup(t *testing.T) (*miniredis.Miniredis, http.Handler) {
	t.Helper()
	mr := miniredis.RunT(t)
	conn := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	router.Mem = conn
	t.Cleanup(func() { conn.Close() })
	return mr, newRouter()
}

func addLink(t *testing.T, alias, target, expiry string) {
	t.Helper()
	if _, err := mapping.AddURL(target, alias, expiry, context.Background(), router.Mem); err != nil {
		t.Fatal(err)
	}
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// waitFor polls because the click is recorded in a goroutine.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func TestQRCode(t *testing.T) {
	t.Setenv("BASE_URL", "https://sho.rt/") // trailing slash must not double up
	_, h := setup(t)
	addLink(t, "abc", "https://example.com", "")

	w := get(h, "/qr/abc")
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("got %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	// The PNG must be exactly the QR of the FULL short URL (BASE_URL + alias).
	want, _ := qrcode.Encode("https://sho.rt/abc", qrcode.Medium, 256)
	if !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatal("QR does not encode https://sho.rt/abc")
	}

	// ?size= : default 256, clamped to [128, 1024], garbage falls back to default.
	for query, wantSize := range map[string]int{"": 256, "?size=512": 512, "?size=10": 128, "?size=99999": 1024, "?size=abc": 256} {
		img, err := png.Decode(get(h, "/qr/abc"+query).Body)
		if err != nil || img.Bounds().Dx() != wantSize {
			t.Errorf("size %q: got width %v err %v, want %d", query, img, err, wantSize)
		}
	}
}

func TestQRDefaultBaseURL(t *testing.T) {
	t.Setenv("BASE_URL", "")
	_, h := setup(t)
	addLink(t, "my-link", "https://example.com", "")
	want, _ := qrcode.Encode("http://localhost:4000/my-link", qrcode.Medium, 256)
	if !bytes.Equal(get(h, "/qr/my-link").Body.Bytes(), want) {
		t.Fatal("default BASE_URL not used")
	}
}

func TestQRNotFoundAndExpired(t *testing.T) {
	mr, h := setup(t)
	if w := get(h, "/qr/nope"); w.Code != 404 {
		t.Fatalf("unknown alias: got %d", w.Code)
	}
	addLink(t, "soon", "https://example.com", time.Now().Add(30*time.Second).Format(time.RFC3339))
	if w := get(h, "/qr/soon"); w.Code != 200 {
		t.Fatalf("before expiry: got %d", w.Code)
	}
	mr.FastForward(time.Minute)
	if w := get(h, "/qr/soon"); w.Code != 404 {
		t.Fatalf("after expiry: got %d", w.Code)
	}
}

// /qr/x must hit the QR handler, /x must still redirect, and an alias that is
// literally "qr" or "stats" must still redirect too.
func TestRoutesDoNotConflict(t *testing.T) {
	_, h := setup(t)
	addLink(t, "abc", "https://example.com", "")
	addLink(t, "qr", "https://qr.example.com", "")

	if w := get(h, "/abc"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "https://example.com" {
		t.Fatalf("/abc: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get(h, "/qr"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "https://qr.example.com" {
		t.Fatalf("/qr: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get(h, "/qr/abc"); w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("/qr/abc is not the QR handler: %d", w.Code)
	}
}

func TestRedirectCountsClicks(t *testing.T) {
	mr, h := setup(t)
	addLink(t, "abc", "https://example.com", "")

	for i := 0; i < 3; i++ {
		if w := get(h, "/abc"); w.Code != http.StatusSeeOther {
			t.Fatalf("redirect %d: got %d", i, w.Code)
		}
	}
	waitFor(t, "clicks == 3", func() bool { return mr.HGet("abc", "clicks") == "3" })
	if _, err := time.Parse(time.RFC3339, mr.HGet("abc", "last_accessed")); err != nil {
		t.Fatalf("last_accessed is not RFC3339: %v", err)
	}

	// A miss must not create a key.
	get(h, "/ghost")
	time.Sleep(100 * time.Millisecond)
	if mr.Exists("ghost") {
		t.Fatal("unknown alias created a key")
	}
}

type statsResp struct {
	Alias        string  `json:"alias"`
	URL          string  `json:"url"`
	Clicks       int64   `json:"clicks"`
	LastAccessed *string `json:"last_accessed"`
	ExpiresAt    *string `json:"expires_at"`
}

func getStats(t *testing.T, h http.Handler, alias string) (int, statsResp) {
	t.Helper()
	w := get(h, "/stats/"+alias)
	var s statsResp
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, s
}

func TestStats(t *testing.T) {
	mr, h := setup(t)
	addLink(t, "abc", "https://example.com", "")

	code, s := getStats(t, h, "abc")
	if code != 200 || s.Alias != "abc" || s.URL != "https://example.com" || s.Clicks != 0 ||
		s.LastAccessed != nil || s.ExpiresAt != nil {
		t.Fatalf("fresh link: %d %+v", code, s)
	}

	get(h, "/abc")
	get(h, "/abc")
	waitFor(t, "2 clicks", func() bool { _, s := getStats(t, h, "abc"); return s.Clicks == 2 })
	_, s = getStats(t, h, "abc")
	if s.LastAccessed == nil {
		t.Fatal("last_accessed missing")
	}

	if code, _ := getStats(t, h, "nope"); code != 404 {
		t.Fatalf("unknown alias: got %d", code)
	}

	// expires_at comes from the TTL.
	addLink(t, "soon", "https://example.com", time.Now().Add(time.Hour).Format(time.RFC3339))
	_, s = getStats(t, h, "soon")
	if s.ExpiresAt == nil {
		t.Fatal("expires_at missing for an expiring link")
	}
	exp, err := time.Parse(time.RFC3339, *s.ExpiresAt)
	if err != nil || time.Until(exp) < 59*time.Minute || time.Until(exp) > 61*time.Minute {
		t.Fatalf("expires_at off: %v %v", *s.ExpiresAt, err)
	}

	mr.FastForward(2 * time.Hour)
	if code, _ := getStats(t, h, "soon"); code != 404 {
		t.Fatalf("expired link stats: got %d", code)
	}
}

// New hash fields (clicks, last_accessed) must not break AddURL / GetAllLinks.
func TestAnalyticsFieldsDoNotBreakExistingLogic(t *testing.T) {
	mr, h := setup(t)
	addLink(t, "abc", "https://example.com", "")
	get(h, "/abc")
	waitFor(t, "click", func() bool { return mr.HGet("abc", "clicks") == "1" })

	// Re-adding the same alias+URL is still idempotent...
	l, err := mapping.AddURL("https://example.com", "abc", "", context.Background(), router.Mem)
	if err != nil || l.Link != "https://example.com" || l.ShortURL != "abc" {
		t.Fatalf("re-add same: %+v %v", l, err)
	}
	// ...and a different URL for the same alias is still rejected.
	if _, err := mapping.AddURL("https://other.com", "abc", "", context.Background(), router.Mem); err == nil {
		t.Fatal("expected 'already exists' error")
	}
	// GetAllLinks still sees exactly one proper link.
	links := mapping.GetAllLinks(context.Background(), router.Mem)
	if len(links) != 1 || links[0].Link != "https://example.com" || links[0].ShortURL != "abc" {
		t.Fatalf("GetAllLinks: %+v", links)
	}
}

// Redirect must not wait for / depend on analytics.
func TestRedirectStillWorksIfAnalyticsFail(t *testing.T) {
	_, h := setup(t)
	addLink(t, "abc", "https://example.com", "")
	// Make the click script fail: clicks holds a non-integer, so HINCRBY errors.
	router.Mem.HSet(context.Background(), "abc", "clicks", "not-a-number")
	w := get(h, "/abc")
	if w.Code != http.StatusSeeOther {
		t.Fatalf("redirect failed: %d", w.Code)
	}
	time.Sleep(100 * time.Millisecond) // let the goroutine log its error
}
