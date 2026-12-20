package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tuzi/cdk-recharge-system/internal/cardplatform"
	"github.com/tuzi/cdk-recharge-system/internal/config"
	"github.com/tuzi/cdk-recharge-system/internal/db"
)

func TestSecurityProCDKOpensAtMostOneCardAcrossMultiplePreviews(t *testing.T) {
	var previewSeq int
	var openCalls int
	var redeemCardIDs []int64

	r := setupGPTRemarkTestEnv(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/cdk/preview":
			previewSeq++
			fmt.Fprintf(w, `{"code":0,"data":{"redemption_token":"tok-multi-%d","product":"gpt","plan":"pro_5x"}}`, previewSeq)
		case "/api/v1/cdk/preflight":
			fmt.Fprintf(w, `{"code":0,"data":{"preflight_token":"pf-real-%d"}}`, previewSeq)
		case "/openapi/v1/cards":
			fmt.Fprint(w, `{"code":0,"data":{"total":1,"list":[{"id":990,"remark":"gpt-pro100","status":"ACTIVE"}]}}`)
		case "/openapi/v1/products":
			fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P5378OX","issuer":"one","min_amount":10,"max_amount":1000}]}`)
		case "/openapi/v1/gpt-direct/card-products":
			fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P5378OX","issuer":"one","bin":"537872","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true}]}`)
		case "/openapi/v1/gpt-direct/card-rules":
			fmt.Fprint(w, `{"code":0,"data":{"product":"gpt","select_priority":[]}}`)
		case "/openapi/v1/cards/open":
			openCalls++
			fmt.Fprint(w, `{"code":0,"data":{"id":990,"product_code":"P5378OX","issuer":"one","status":"ACTIVE"}}`)
		case "/openapi/v1/cards/990/remark":
			fmt.Fprint(w, `{"code":0,"msg":"已保存"}`)
		case "/openapi/v1/gpt-direct/cdks/redeem":
			var body cardplatform.OwnerCDKRedeemRequest
			_ = json.NewDecoder(req.Body).Decode(&body)
			redeemCardIDs = append(redeemCardIDs, body.CardID)
			fmt.Fprintf(w, `{"code":0,"data":{"order":{"order_id":500,"card_id":%d}}}`, body.CardID)
		default:
			t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	r.POST("/preflight", PublicCDKPreflight)

	// First preview -> preflight -> redeem opens card 990.
	if w := postJSONWithDevice(r, "/preview", `{"code":"CDK-PRO-SINGLE"}`, "dev-s"); w.Code != http.StatusOK {
		t.Fatalf("preview1 failed: %d %s", w.Code, w.Body)
	}
	if w := postJSONWithDevice(r, "/preflight", `{"redemption_token":"tok-multi-1","credential":{"mode":"session","session":"s1"}}`, "dev-s"); w.Code != http.StatusOK {
		t.Fatalf("preflight1 failed: %d %s", w.Code, w.Body)
	}
	if w := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-multi-1","preflight_token":"pf-real-1"}`, "dev-s"); w.Code != http.StatusOK {
		t.Fatalf("redeem1 failed: %d %s", w.Code, w.Body)
	}

	// Second preview with the SAME CDK (new redemption_token) -> preflight -> redeem MUST reuse 990 without opening a new card!
	if w := postJSONWithDevice(r, "/preview", `{"code":"cdk-pro-single"}`, "dev-s"); w.Code != http.StatusOK {
		t.Fatalf("preview2 failed: %d %s", w.Code, w.Body)
	}
	if w := postJSONWithDevice(r, "/preflight", `{"redemption_token":"tok-multi-2","credential":{"mode":"session","session":"s1"}}`, "dev-s"); w.Code != http.StatusOK {
		t.Fatalf("preflight2 failed: %d %s", w.Code, w.Body)
	}
	if w := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-multi-2","preflight_token":"pf-real-2"}`, "dev-s"); w.Code != http.StatusOK {
		t.Fatalf("redeem2 failed: %d %s", w.Code, w.Body)
	}

	if openCalls != 1 {
		t.Fatalf("expected exactly 1 OpenCard call for the same CDK across 2 previews, got %d", openCalls)
	}
	if len(redeemCardIDs) != 2 || redeemCardIDs[0] != 990 || redeemCardIDs[1] != 990 {
		t.Fatalf("expected both redeems to reuse card 990, got %v", redeemCardIDs)
	}
}

func TestSecurityForgedPreflightCannotTriggerOpenCard(t *testing.T) {
	var openCalls int
	r := setupGPTRemarkTestEnv(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/cdk/preview":
			fmt.Fprint(w, `{"code":0,"data":{"redemption_token":"tok-forged","product":"gpt","plan":"pro_20x"}}`)
		case "/openapi/v1/cards/open":
			openCalls++
			w.WriteHeader(http.StatusInternalServerError)
		default:
			t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	if w := postJSONWithDevice(r, "/preview", `{"code":"CDK-FORGED"}`, "dev-f"); w.Code != http.StatusOK {
		t.Fatalf("preview failed: %d %s", w.Code, w.Body)
	}
	// Bypass postJSONWithDevice's test preflight seeder by calling router directly with a fake preflight token.
	req := httptest.NewRequest(http.MethodPost, "/redeem", strings.NewReader(`{"redemption_token":"tok-forged","preflight_token":"fake-forged-token"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Redemption-Device", "dev-f")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict || openCalls != 0 {
		t.Fatalf("forged preflight must return 409 with 0 OpenCard calls, got code=%d openCalls=%d body=%s", rec.Code, openCalls, rec.Body)
	}
}

func TestSecurityPreflightDoesNotWriteOnFailureAndRejectsOversizedBody(t *testing.T) {
	resetPublicRateLimitersForTest()
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "preflight.sqlite"))
	t.Setenv("INSTALL_MODE", "wizard")
	t.Setenv("SETUP_BOOTSTRAP_TOKEN", "isolated-pf-test")
	if err := db.Init(&config.DatabaseConfig{}); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":400,"error":"bad token"}`)
	}))
	defer srv.Close()
	t.Setenv("CARD_API_BASE", srv.URL)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/preflight", PublicCDKPreflight)

	// 1. Upstream 400 must NOT persist session binding.
	body := `{"code":"VICTIM-CDK","redemption_token":"tok-bad","credential":{"mode":"session","session":"attacker-session-payload"}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/preflight", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 from upstream, got %d", rec.Code)
	}
	var count int
	if err := db.DB.QueryRow(`SELECT COUNT(*) FROM cdk_session_bindings`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected 0 session bindings on failed preflight, got %d", count)
	}

	// 2. Oversized >128KB payload must be rejected with 400.
	huge := `{"code":"HUGE","credential":{"mode":"session","session":"` + strings.Repeat("A", 140*1024) + `"}}`
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/preflight", strings.NewReader(huge))
	req2.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized preflight body, got %d", rec2.Code)
	}
}

func TestSecurityPublicIPRateLimiterAndEviction(t *testing.T) {
	limiter := newIPRateLimiter(2, time.Minute)
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if !limiter.allow("1.2.3.4", base) || !limiter.allow("1.2.3.4", base.Add(time.Second)) {
		t.Fatal("first 2 requests should be allowed")
	}
	if limiter.allow("1.2.3.4", base.Add(2*time.Second)) {
		t.Fatal("3rd request in window should be rejected")
	}
	if !limiter.allow("5.6.7.8", base.Add(2*time.Second)) {
		t.Fatal("different IP should not be blocked")
	}
	// After window expires, old entries should be evicted and IP allowed again.
	after := base.Add(2 * time.Minute)
	if !limiter.allow("1.2.3.4", after) {
		t.Fatal("expired IP should be allowed again")
	}
	limiter.mu.Lock()
	_, hasOther := limiter.hits["5.6.7.8"]
	limiter.mu.Unlock()
	if hasOther {
		t.Fatal("expected expired IP 5.6.7.8 to be garbage collected")
	}
}
