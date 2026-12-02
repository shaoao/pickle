package hg

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var testPNG = []byte("\x89PNG\r\n\x1a\nfake-qr")

// accountFixture serves the passport site and the account API from one TLS
// server; routes map a path to its handler.
type accountFixture struct {
	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	hits   map[string]int
}

func (f *accountFixture) handle(path string, h http.HandlerFunc) {
	f.mu.Lock()
	f.routes[path] = h
	f.mu.Unlock()
}

func (f *accountFixture) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func newTestAccount(t *testing.T) (*AccountService, *accountFixture) {
	t.Helper()
	f := &accountFixture{routes: map[string]http.HandlerFunc{}, hits: map[string]int{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits[r.URL.Path]++
		h := f.routes[r.URL.Path]
		f.mu.Unlock()
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	s := &AccountService{
		sessionPath:    filepath.Join(t.TempDir(), sessionFileName),
		apiBase:        srv.URL,
		passport:       srv.URL,
		transport:      srv.Client().Transport,
		now:            time.Now,
		attempts:       map[string]*qrAttempt{},
		readbackDelays: []time.Duration{0, 0, 0},
		device: func(context.Context) (deviceIdentity, error) {
			return deviceIdentity{DeviceID: "1234567890123456", InstallID: "2234567890123456", CDID: "cd", OpenUDID: "ou"}, nil
		},
	}
	return s, f
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func qrData(token string) map[string]any {
	return map[string]any{"message": "success", "data": map[string]any{
		"token": token, "qrcode": "data:image/png;base64," + base64.StdEncoding.EncodeToString(testPNG), "expire_time": 120,
	}}
}

func profileOK(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"user_id": 42, "biz_user_id": "7001", "user_name": "红果用户甲"}})
}

func TestQRLoginVerifiesThenSavesSession(t *testing.T) {
	s, f := newTestAccount(t)
	f.handle("/passport/web/get_qrcode/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("aid") != "513755" || r.Header.Get("Origin") == "" {
			t.Errorf("get_qrcode query=%s origin=%q", r.URL.RawQuery, r.Header.Get("Origin"))
		}
		http.SetCookie(w, &http.Cookie{Name: "passport_csrf_token", Value: "csrf1", Path: "/"})
		writeJSON(w, qrData("tok1"))
	})
	polls := 0
	f.handle("/passport/web/check_qrconnect/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-tt-passport-csrf-token") != "csrf1" || r.URL.Query().Get("token") != "tok1" {
			t.Errorf("poll csrf=%q token=%q", r.Header.Get("x-tt-passport-csrf-token"), r.URL.Query().Get("token"))
		}
		polls++
		if polls == 1 {
			writeJSON(w, map[string]any{"data": map[string]any{"status": "2"}})
			return
		}
		writeJSON(w, map[string]any{"data": map[string]any{"status": "3", "redirect_url": "/passport/sso/finish?ticket=t"}})
	})
	f.handle("/passport/sso/finish", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sessionid", Value: "sess1", Path: "/"})
		http.SetCookie(w, &http.Cookie{Name: "tracking", Value: "drop-me", Path: "/"})
		w.Header().Set("x-tt-token", "ttok1")
		http.Redirect(w, r, "/", http.StatusFound)
	})
	f.handle("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	f.handle("/reading/user/info/v1/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "sessionid=sess1") || r.Header.Get("x-tt-token") != "ttok1" || r.Header.Get("x-gorgon") == "" {
			t.Errorf("profile request cookie=%q token=%q", r.Header.Get("Cookie"), r.Header.Get("x-tt-token"))
		}
		profileOK(w, r)
	})

	ctx := context.Background()
	qr, err := s.QRGenerate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(qr.ImageBytes) != string(testPNG) || qr.AttemptID == "" || qr.AttemptID == "tok1" {
		t.Fatalf("qr = %+v", qr)
	}
	if res, err := s.QRPoll(ctx, qr.AttemptID); err != nil || res.Status != QRScanned {
		t.Fatalf("first poll = %+v, %v", res, err)
	}
	res, err := s.QRPoll(ctx, qr.AttemptID)
	if err != nil || res.Status != QRConfirmed {
		t.Fatalf("confirm poll = %+v, %v", res, err)
	}
	if s.LoggedIn() {
		t.Fatal("logged in before verification")
	}
	acc, err := s.QRComplete(ctx, qr.AttemptID)
	if err != nil || acc.Name != "红果用户甲" || acc.BizUserID != "7001" {
		t.Fatalf("complete = %+v, %v", acc, err)
	}
	if !s.LoggedIn() {
		t.Fatal("not logged in after confirm")
	}
	info, err := os.Stat(s.sessionPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("session file %v, %v", info, err)
	}
	raw, _ := os.ReadFile(s.sessionPath)
	if !strings.Contains(string(raw), "sessionid=sess1") || strings.Contains(string(raw), "tracking") || !strings.Contains(string(raw), "ttok1") {
		t.Fatalf("saved session = %s", raw)
	}

	reloaded := &AccountService{sessionPath: s.sessionPath, attempts: map[string]*qrAttempt{}}
	reloaded.loadSession()
	if !reloaded.LoggedIn() || reloaded.CurrentAccount().Name != "红果用户甲" {
		t.Fatal("saved session did not load")
	}
}

func TestQRRedirectAllowlist(t *testing.T) {
	s := &AccountService{passport: passportBase}
	base, _ := url.Parse(passportBase + "/")
	cases := map[string]bool{
		"/passport/sso/finish":                    true,
		"https://www.hongguoduanju.com/":          true,
		"https://security.snssdk.com/passport/x":  true,
		"https://hongguoduanju.com:443/passport/": true,
		"http://hongguoduanju.com/passport/":      false,
		"https://evil.example/passport/":          false,
		"https://hongguoduanju.com.evil.example/": false,
		"https://hongguoduanju.com/account/":      false,
		"https://user:pw@hongguoduanju.com/":      false,
		"https://hongguoduanju.com:8443/passport": false,
		"": false,
	}
	for raw, ok := range cases {
		if _, err := s.trustedRedirect(base, raw); (err == nil) != ok {
			t.Errorf("trustedRedirect(%q) err=%v, want ok=%v", raw, err, ok)
		}
	}
}

func TestQRConfirmWithForeignRedirectSavesNothing(t *testing.T) {
	s, f := newTestAccount(t)
	f.handle("/passport/web/get_qrcode/", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, qrData("tok")) })
	f.handle("/passport/web/check_qrconnect/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"data": map[string]any{"status": "3", "redirect_url": "https://evil.example/passport/steal"}})
	})
	qr, err := s.QRGenerate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.QRPoll(context.Background(), qr.AttemptID); err == nil {
		t.Fatal("foreign redirect accepted")
	}
	if s.LoggedIn() {
		t.Fatal("logged in through a foreign redirect")
	}
	if _, err := os.Stat(s.sessionPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session file written: %v", err)
	}
}

func TestQRUnprovisionedAccountIsNotSaved(t *testing.T) {
	s, f := newTestAccount(t)
	f.handle("/passport/web/get_qrcode/", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, qrData("tok")) })
	f.handle("/passport/web/check_qrconnect/", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sessionid", Value: "s", Path: "/"})
		writeJSON(w, map[string]any{"data": map[string]any{"status": "confirmed"}})
	})
	f.handle("/reading/user/info/v1/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"user_id": "42", "biz_user_id": ""}})
	})
	qr, err := s.QRGenerate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res, err := s.QRPoll(context.Background(), qr.AttemptID); err != nil || res.Status != QRConfirmed {
		t.Fatalf("poll = %+v, %v", res, err)
	}
	if _, err := s.QRComplete(context.Background(), qr.AttemptID); !errors.Is(err, ErrAccountNotProvisioned) {
		t.Fatalf("err = %v, want ErrAccountNotProvisioned", err)
	}
	if s.LoggedIn() {
		t.Fatal("unprovisioned account saved")
	}
}

func TestQRStatusMapping(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   QRStatus
		gone   bool
	}{
		{"1", QRWaiting, false},
		{"new", QRWaiting, false},
		{"4", QRRefreshed, false},
		{"5", QRExpired, true},
		{"expired", QRExpired, true},
		{"6", QRCancelled, true},
		{"rejected", QRCancelled, true},
	} {
		s, f := newTestAccount(t)
		f.handle("/passport/web/get_qrcode/", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, qrData("tok")) })
		f.handle("/passport/web/check_qrconnect/", func(w http.ResponseWriter, r *http.Request) {
			data := qrData("tok2")["data"].(map[string]any)
			data["status"] = tc.status
			writeJSON(w, map[string]any{"data": data})
		})
		qr, err := s.QRGenerate(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.QRPoll(context.Background(), qr.AttemptID)
		if err != nil || res.Status != tc.want {
			t.Fatalf("status %s: %+v, %v", tc.status, res, err)
		}
		if tc.want == QRRefreshed && string(res.ImageBytes) != string(testPNG) {
			t.Fatalf("refresh carried no image")
		}
		if _, err := s.QRPoll(context.Background(), qr.AttemptID); errors.Is(err, ErrQRAttemptGone) != tc.gone {
			t.Fatalf("status %s: attempt gone = %v, want %v", tc.status, errors.Is(err, ErrQRAttemptGone), tc.gone)
		}
	}
}

func TestLogoutDeletesSessionAndDropsAttempts(t *testing.T) {
	s, f := newTestAccount(t)
	f.handle("/passport/web/get_qrcode/", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, qrData("tok")) })
	if err := writeSessionFile(s.sessionPath, &accountSession{Cookie: "sessionid=x", Account: Account{BizUserID: "1"}}); err != nil {
		t.Fatal(err)
	}
	s.loadSession()
	qr, err := s.QRGenerate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Logout(); err != nil {
		t.Fatal(err)
	}
	if s.LoggedIn() || s.CurrentAccount() != (Account{}) {
		t.Fatal("still logged in")
	}
	if _, err := os.Stat(s.sessionPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session file survived logout: %v", err)
	}
	if _, err := s.QRPoll(context.Background(), qr.AttemptID); !errors.Is(err, ErrQRAttemptGone) {
		t.Fatalf("attempt survived logout: %v", err)
	}
	if _, err := s.CloudHistory(context.Background(), BookTypeSeries, 0, 20); !errors.Is(err, ErrNotLoggedIn) {
		t.Fatalf("account call after logout: %v", err)
	}
}
