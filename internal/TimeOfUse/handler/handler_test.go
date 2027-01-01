package handler

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Tylores/egot/internal/egotserver/identity"
	"github.com/Tylores/egot/internal/operator"
	"github.com/Tylores/egot/internal/registry"
	"github.com/Tylores/egot/internal/simclock"
	"github.com/Tylores/egot/sep"
)

func TestGETTimeCSIP(t *testing.T) {
	reg := registry.New(":memory:")
	reg.Load()
	defer reg.Close()

	h := NewHandler()

	// Mock TLS and LFDI
	cert := &x509.Certificate{Raw: []byte("test-cert")}
	lfdi := fmt.Sprintf("%X", sha256.Sum256(cert.Raw))[0:40]
	reg.RegisterLFDI(lfdi, "123", "Test Device")

	req := httptest.NewRequest("GET", "/tm", nil)
	req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}

	w := httptest.NewRecorder()
	identity.Authenticate(reg, http.HandlerFunc(h.GETTime)).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected status 200, got %d", w.Code)
	}

	var resp sep.Time
	if err := xml.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if resp.Quality != 7 {
		t.Errorf("Expected Quality = 7, got %v", resp.Quality)
	}

	now := time.Now().Unix()
	if int64(resp.CurrentTime) < now-5 || int64(resp.CurrentTime) > now+5 {
		t.Errorf("Expected CurrentTime close to %d, got %d", now, resp.CurrentTime)
	}
}

func TestConcurrentClockSwap(t *testing.T) {
	h := NewHandler()
	service := operator.NewService(nil, nil)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				c := simclock.New()
				c.SetUnix(int64(j))
				h.SetClock(c)
				service.SetClock(c)
				w := httptest.NewRecorder()
				h.GETTime(w, httptest.NewRequest("GET", "/tm", nil))
				if w.Code != 200 {
					t.Errorf("GET /tm returned %d", w.Code)
				}
				if _, sim := service.Clock().Snapshot(); !sim {
					t.Error("expected simulated clock")
				}
			}
		}()
	}
	wg.Wait()
}
