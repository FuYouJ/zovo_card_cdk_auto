package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tuzi/cdk-recharge-system/internal/config"
	"github.com/tuzi/cdk-recharge-system/internal/db"
)

func TestGPTRemarkPolicyKeepsOtherProductsOnPublicRedeem(t *testing.T) {
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "redeem.sqlite"))
	t.Setenv("INSTALL_MODE", "wizard")
	t.Setenv("SETUP_BOOTSTRAP_TOKEN", "isolated-product-test")
	t.Setenv(restrictedCDKRemarkEnv, "GPT")
	t.Setenv("GPT_REDEEM_API_KEY_FILE", "")
	if err := db.Init(&config.DatabaseConfig{}); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	router := gin.New()
	router.POST("/preview", PublicCDKPreview)
	router.POST("/redeem", PublicCDKRedeem)
	for _, tc := range []struct{ name, product, plan string }{
		{"gemini", "gemini", "ai_pro_monthly"},
		{"devin", "devin", "pro_monthly"},
		{"hermes", "nous", "hermes_plus"},
		{"gemini without product", "", "gemini_ai_pro_monthly"},
		{"devin without product", "", "devin_pro_monthly"},
		{"hermes without product", "", "nous_hermes_plus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := "fixture-" + tc.plan
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/cdk/preview":
					fmt.Fprintf(w, `{"code":0,"data":{"redemption_token":%q,"product":%q,"plan":%q}}`, token, tc.product, tc.plan)
				case "/api/v1/cdk/redeem":
					var body struct {
						Token      string            `json:"redemption_token"`
						Credential map[string]string `json:"credential"`
						CardID     json.RawMessage   `json:"card_id"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if body.Token != token || body.Credential["session"] != "fixture-login" ||
						len(body.CardID) != 0 || r.Header.Get("X-API-Key") != "" {
						t.Error("public redeem did not forward the original product credentials")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					fmt.Fprint(w, `{"code":0,"data":{"task_id":"upstream-task"}}`)
				default:
					t.Errorf("unexpected upstream route %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer upstream.Close()
			t.Setenv("CARD_API_BASE", upstream.URL)

			request := func(path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Redemption-Device", "device")
				w := httptest.NewRecorder()
				router.ServeHTTP(w, r)
				return w
			}
			if w := request("/preview", `{"code":"FIXTURE-CDK"}`); w.Code != http.StatusOK ||
				!strings.Contains(w.Body.String(), token) {
				t.Fatalf("preview failed: %d %s", w.Code, w.Body)
			}
			body := fmt.Sprintf(`{"redemption_token":%q,"credential":{"mode":"session","session":"fixture-login"}}`, token)
			if w := request("/redeem", body); w.Code != http.StatusOK ||
				!strings.Contains(w.Body.String(), "upstream-task") {
				t.Fatalf("public redeem failed: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestGPTCardPolicyUsesVerifiedPreviewAndKeepsOriginalAllocation(t *testing.T) {
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "redeem.sqlite"))
	t.Setenv("INSTALL_MODE", "wizard")
	t.Setenv("SETUP_BOOTSTRAP_TOKEN", "isolated-test-install-token")
	t.Setenv(restrictedCDKRemarkEnv, "GPT")
	t.Setenv("GPT_REDEEM_API_ORIGIN", "https://zovocard.com")
	t.Setenv("GPT_REDEEM_API_KEY_FILE", "")
	if err := db.Init(&config.DatabaseConfig{}); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	router := gin.New()
	router.POST("/redeem", PublicCDKRedeem)
	request := func(body string) int {
		r := httptest.NewRequest(http.MethodPost, "/redeem", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Redemption-Device", "device")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w.Code
	}
	body := `{"redemption_token":"verified-token","preflight_token":"account-check","product":"grok","card_id":123}`
	if got := request(body); got != http.StatusConflict {
		t.Fatalf("unverified client data bypassed policy: %d", got)
	}
	ctx := context.Background()
	preview := json.RawMessage(`{"code":0,"data":{"redemption_token":"verified-token","product":"gpt","plan":"go"}}`)
	if err := rememberOwnerPreview(ctx, preview, "device"); err != nil {
		t.Fatal(err)
	}
	if got := request(body); got != http.StatusServiceUnavailable {
		t.Fatalf("missing key took the public path: %d", got)
	}
	token, device := ownerDigest("verified-token"), ownerDigest("device")
	now := time.Now().Unix()
	for _, card := range []int64{11, 12} {
		s, err := db.LockCDKOwnerCard(ctx, token, device, ownerDigest("account-check"), card, now)
		if err != nil || s.CardID != 11 || s.PreflightDigest != ownerDigest("account-check") {
			t.Fatal("retry changed the original selected card", err)
		}
	}
}
