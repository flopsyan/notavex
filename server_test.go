package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"
)

func TestSessionIsRenewedOnceADayOld(t *testing.T) {
	dir := t.TempDir()
	us := newTestUsers(t)
	us.Create("alice", "Alice", "hunter2", true)
	u, _ := us.Authenticate("alice", "hunter2")
	a, err := newAuth(us, false, dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(filepath.Join(dir, "notavex.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := NewServer(store, a, fstest.MapFS{}).Routes()

	renewed := func(issuedAgo time.Duration) bool {
		tok := a.issueToken(u, time.Now().Add(sessionMaxAge-issuedAgo))
		req := httptest.NewRequest(http.MethodGet, "/api/memos", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == sessionCookie && a.userFromToken(c.Value) != nil {
				return true
			}
		}
		return false
	}
	if renewed(time.Hour) {
		t.Error("a session issued an hour ago was renewed")
	}
	if !renewed(25 * time.Hour) {
		t.Error("a session issued 25 hours ago was not renewed")
	}
}
