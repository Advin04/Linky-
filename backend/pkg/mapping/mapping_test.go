package mapping

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newConn(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	conn := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { conn.Close() })
	return mr, conn
}

func TestRecordClickIncrementsAtomically(t *testing.T) {
	mr, conn := newConn(t)
	ctx := context.Background()
	AddURL("https://example.com", "abc", "", ctx, conn)

	done := make(chan struct{})
	for i := 0; i < 20; i++ {
		go func() { RecordClick(ctx, conn, "abc"); done <- struct{}{} }()
	}
	for i := 0; i < 20; i++ {
		<-done
	}
	if got := mr.HGet("abc", "clicks"); got != "20" {
		t.Fatalf("clicks = %q, want 20", got)
	}
}

// If the link expired, RecordClick must NOT recreate it as a ghost hash.
func TestRecordClickDoesNotResurrectExpiredKey(t *testing.T) {
	mr, conn := newConn(t)
	ctx := context.Background()
	AddURL("https://example.com", "abc", time.Now().Add(30*time.Second).Format(time.RFC3339), ctx, conn)
	mr.FastForward(time.Minute)

	if err := RecordClick(ctx, conn, "abc"); err != nil {
		t.Fatal(err)
	}
	if mr.Exists("abc") {
		t.Fatal("expired key was resurrected by RecordClick")
	}
}

func TestRecordClickErrorWhenRedisDown(t *testing.T) {
	mr, conn := newConn(t)
	mr.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := RecordClick(ctx, conn, "abc"); err == nil {
		t.Fatal("expected an error when Redis is down")
	}
}
