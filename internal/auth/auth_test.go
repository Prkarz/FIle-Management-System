package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPasswordAndJWTCookieMiddleware(t *testing.T) {
	hash, err := HashPassword("supersecret123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if err := CheckPassword(hash, "supersecret123"); err != nil {
		t.Fatalf("CheckPassword valid: %v", err)
	}
	if err := CheckPassword(hash, "wrong"); err == nil {
		t.Fatal("expected CheckPassword failure for wrong password")
	}

	mgr := NewManager("test-secret-key", time.Hour, false)
	tok, err := mgr.IssueToken("user-123", "alice@example.com")
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}

	// Test SetCookie flags
	cookieRec := httptest.NewRecorder()
	mgr.SetCookie(cookieRec, tok)
	cookies := cookieRec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Name != DefaultCookieName {
		t.Fatalf("unexpected cookie attributes: %+v", cookies)
	}

	// Protected handler succeeds with cookie
	protected := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, ok := UserFromContext(r.Context())
		if !ok || c.UserID != "user-123" || c.Email != "alice@example.com" {
			t.Fatalf("unexpected claims in context: %+v, ok=%v", c, ok)
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookies[0])
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated status = %d, want 200", rec.Code)
	}

	// Unauthenticated HTMX request gets HX-Redirect + 401
	hxReq := httptest.NewRequest(http.MethodGet, "/partials/nodes", nil)
	hxReq.Header.Set("HX-Request", "true")
	hxRec := httptest.NewRecorder()
	protected.ServeHTTP(hxRec, hxReq)
	if hxRec.Code != http.StatusUnauthorized || hxRec.Header().Get("HX-Redirect") != "/login" {
		t.Fatalf("unauthenticated HX response = %d / %q", hxRec.Code, hxRec.Header().Get("HX-Redirect"))
	}
}
