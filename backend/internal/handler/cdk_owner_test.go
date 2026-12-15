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
	"github.com/tuzi/cdk-recharge-system/internal/cardplatform"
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

func setupGPTRemarkTestEnv(t *testing.T, upstreamHandler http.HandlerFunc) *gin.Engine {
	t.Helper()
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "redeem.sqlite"))
	t.Setenv("INSTALL_MODE", "wizard")
	t.Setenv("SETUP_BOOTSTRAP_TOKEN", "isolated-auto-open-test")
	t.Setenv(restrictedCDKRemarkEnv, "GPT")
	if err := db.Init(&config.DatabaseConfig{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	srv := httptest.NewServer(upstreamHandler)
	t.Cleanup(srv.Close)
	t.Setenv("CARD_API_BASE", srv.URL)

	prevResolver := resolveCDKOwner
	resolveCDKOwner = func() (*cardplatform.Client, error) {
		return cardplatform.New(cardplatform.Config{SiteBase: srv.URL, APIKey: "owner-test-key"}), nil
	}
	t.Cleanup(func() { resolveCDKOwner = prevResolver })

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/preview", PublicCDKPreview)
	r.POST("/redeem", PublicCDKRedeem)
	return r
}

func postJSONWithDevice(r *gin.Engine, path, body, device string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Redemption-Device", device)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestGPTAutoOpenCardWhenNoGPTRemarkCardExists(t *testing.T) {
	var cards = []map[string]any{
		{"id": 10, "remark": "OTHER", "status": "ACTIVE"},
	}
	var openedID int64 = 701
	var redeemCardID int64
	var openReq cardplatform.OpenCardRequest
	var openIdemKey string

	r := setupGPTRemarkTestEnv(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/cdk/preview":
			fmt.Fprint(w, `{"code":0,"data":{"redemption_token":"tok-auto-1","product":"gpt","plan":"plus"}}`)
		case "/openapi/v1/cards":
			b, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"total": len(cards), "list": cards}})
			_, _ = w.Write(b)
		case "/openapi/v1/products":
			fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P5378OX","issuer":"one","min_amount":10,"max_amount":1000,"google_chatgpt_blocked":true}]}`)
		case "/openapi/v1/gpt-direct/card-products":
			fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P5378OX","issuer":"one","bin":"537872","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true}]}`)
		case "/openapi/v1/gpt-direct/card-rules":
			fmt.Fprint(w, `{"code":0,"data":{"product":"gpt","select_priority":[]}}`)
		case "/openapi/v1/cards/open":
			openIdemKey = req.Header.Get("Idempotency-Key")
			if err := json.NewDecoder(req.Body).Decode(&openReq); err != nil {
				t.Fatal(err)
			}
			cards = append(cards, map[string]any{"id": openedID, "remark": "", "status": "ACTIVE"})
			fmt.Fprintf(w, `{"code":0,"data":{"id":%d,"product_code":"P5378OX","issuer":"one","status":"ACTIVE"}}`, openedID)
		case "/openapi/v1/cards/701/remark":
			var body map[string]string
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body["remark"] != "GPT" {
				t.Fatalf("unexpected remark %q", body["remark"])
			}
			for _, c := range cards {
				if c["id"] == openedID {
					c["remark"] = body["remark"]
				}
			}
			fmt.Fprint(w, `{"code":0,"msg":"已保存"}`)
		case "/openapi/v1/gpt-direct/cdks/redeem":
			var body cardplatform.OwnerCDKRedeemRequest
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			redeemCardID = body.CardID
			fmt.Fprintf(w, `{"code":0,"data":{"order":{"order_id":99,"card_id":%d}}}`, body.CardID)
		default:
			t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	if w := postJSONWithDevice(r, "/preview", `{"code":"CDK-1"}`, "dev-1"); w.Code != http.StatusOK {
		t.Fatalf("preview failed: %d %s", w.Code, w.Body)
	}
	w := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-auto-1","preflight_token":"pre-1"}`, "dev-1")
	if w.Code != http.StatusOK {
		t.Fatalf("redeem failed: %d %s", w.Code, w.Body)
	}
	if redeemCardID != 701 || openReq.ProductCode != "P5378OX" || openReq.InitAmount != 10 || openIdemKey == "" {
		t.Fatalf("unexpected auto-open state: redeemCardID=%d openReq=%+v idem=%q", redeemCardID, openReq, openIdemKey)
	}
}

func TestGPTAutoOpenCardWhenExistingGPTCardsSkippedOrBlocked(t *testing.T) {
	var openCalls int
	var redeemCardID int64

	r := setupGPTRemarkTestEnv(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/cdk/preview":
			fmt.Fprint(w, `{"code":0,"data":{"redemption_token":"tok-auto-2","product":"gpt","plan":"plus"}}`)
		case "/openapi/v1/cards":
			fmt.Fprint(w, `{"code":0,"data":{"total":2,"list":[{"id":11,"remark":"GPT-1","status":"ACTIVE"},{"id":12,"remark":"GPT-2","status":"ACTIVE"}]}}`)
		case "/openapi/v1/gpt-direct/card-pool/schedule":
			// Card 11 is locally blocked; card 12 is skipped by schedule.
			fmt.Fprint(w, `{"code":0,"data":{"candidates":[{"card_id":12,"rank":1,"skip":true}]}}`)
		case "/openapi/v1/products":
			fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P5378OX","issuer":"one","min_amount":10,"max_amount":1000}]}`)
		case "/openapi/v1/gpt-direct/card-products":
			fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P5378OX","issuer":"one","bin":"537872","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true}]}`)
		case "/openapi/v1/gpt-direct/card-rules":
			fmt.Fprint(w, `{"code":0,"data":{"product":"gpt","select_priority":[]}}`)
		case "/openapi/v1/cards/open":
			openCalls++
			fmt.Fprint(w, `{"code":0,"data":{"id":702,"product_code":"P5378OX","issuer":"one","status":"ACTIVE"}}`)
		case "/openapi/v1/cards/702/remark":
			fmt.Fprint(w, `{"code":0,"msg":"已保存"}`)
		case "/openapi/v1/gpt-direct/cdks/redeem":
			var body cardplatform.OwnerCDKRedeemRequest
			_ = json.NewDecoder(req.Body).Decode(&body)
			redeemCardID = body.CardID
			fmt.Fprint(w, `{"code":0,"data":{"order":{"order_id":100,"card_id":702}}}`)
		default:
			t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if err := db.UpsertCardBlock(db.CardBlockEntry{CardID: 11, CardLastFour: "1111", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	if w := postJSONWithDevice(r, "/preview", `{"code":"CDK-2"}`, "dev-2"); w.Code != http.StatusOK {
		t.Fatalf("preview failed: %d %s", w.Code, w.Body)
	}
	w := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-auto-2","preflight_token":"pre-2"}`, "dev-2")
	if w.Code != http.StatusOK || openCalls != 1 || redeemCardID != 702 {
		t.Fatalf("expected auto-open on skip/block: code=%d body=%s openCalls=%d redeemCardID=%d", w.Code, w.Body, openCalls, redeemCardID)
	}
}

func TestGPTAutoOpenIdempotentRetryOnRemarkFailure(t *testing.T) {
	var openIdemKeys []string
	var remarkCalls int
	var cardTagged bool
	var redeemCardID int64

	r := setupGPTRemarkTestEnv(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/cdk/preview":
			fmt.Fprint(w, `{"code":0,"data":{"redemption_token":"tok-retry","product":"gpt","plan":"plus"}}`)
		case "/openapi/v1/cards":
			if cardTagged {
				fmt.Fprint(w, `{"code":0,"data":{"total":1,"list":[{"id":703,"remark":"GPT","status":"ACTIVE"}]}}`)
			} else {
				fmt.Fprint(w, `{"code":0,"data":{"total":0,"list":[]}}`)
			}
		case "/openapi/v1/products":
			fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P5378OX","issuer":"one","min_amount":10,"max_amount":1000}]}`)
		case "/openapi/v1/gpt-direct/card-products":
			fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P5378OX","issuer":"one","bin":"537872","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true}]}`)
		case "/openapi/v1/gpt-direct/card-rules":
			fmt.Fprint(w, `{"code":0,"data":{"product":"gpt","select_priority":[]}}`)
		case "/openapi/v1/cards/open":
			openIdemKeys = append(openIdemKeys, req.Header.Get("Idempotency-Key"))
			// Simulated idempotent replay: same card ID 703 returned on both calls.
			fmt.Fprint(w, `{"code":0,"data":{"id":703,"product_code":"P5378OX","issuer":"one","status":"ACTIVE"}}`)
		case "/openapi/v1/cards/703/remark":
			remarkCalls++
			if remarkCalls == 1 {
				w.WriteHeader(http.StatusBadGateway)
				fmt.Fprint(w, `{"code":502,"msg":"remark temporary failure"}`)
				return
			}
			cardTagged = true
			fmt.Fprint(w, `{"code":0,"msg":"已保存"}`)
		case "/openapi/v1/gpt-direct/cdks/redeem":
			var body cardplatform.OwnerCDKRedeemRequest
			_ = json.NewDecoder(req.Body).Decode(&body)
			redeemCardID = body.CardID
			fmt.Fprint(w, `{"code":0,"data":{"order":{"order_id":101,"card_id":703}}}`)
		default:
			t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	if w := postJSONWithDevice(r, "/preview", `{"code":"CDK-RETRY"}`, "dev-r"); w.Code != http.StatusOK {
		t.Fatalf("preview failed: %d", w.Code)
	}
	w1 := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-retry","preflight_token":"pre-r"}`, "dev-r")
	if w1.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 when remark fails, got %d %s", w1.Code, w1.Body)
	}
	w2 := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-retry","preflight_token":"pre-r"}`, "dev-r")
	if w2.Code != http.StatusOK || redeemCardID != 703 {
		t.Fatalf("expected retry success on card 703, got %d %s redeemCardID=%d", w2.Code, w2.Body, redeemCardID)
	}
	if len(openIdemKeys) != 2 || openIdemKeys[0] == "" || openIdemKeys[0] != openIdemKeys[1] {
		t.Fatalf("expected identical Idempotency-Key across retry, got %v", openIdemKeys)
	}
}

func TestGPTAutoOpenFailoverAcrossIssuersAndInsufficientBalance(t *testing.T) {
	t.Run("channel_unavailable fails over to second issuer with distinct key", func(t *testing.T) {
		var openKeys []string
		var openProducts []string
		var redeemCardID int64

		r := setupGPTRemarkTestEnv(t, func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch req.URL.Path {
			case "/api/v1/cdk/preview":
				fmt.Fprint(w, `{"code":0,"data":{"redemption_token":"tok-failover","product":"gpt","plan":"plus"}}`)
			case "/openapi/v1/cards":
				fmt.Fprint(w, `{"code":0,"data":{"total":0,"list":[]}}`)
			case "/openapi/v1/products":
				fmt.Fprint(w, `{"code":0,"data":[
					{"product_code":"P_ONE_A","issuer":"one","min_amount":10},
					{"product_code":"P_ONE_B","issuer":"one","min_amount":10},
					{"product_code":"P_TWO_A","issuer":"two","min_amount":15}
				]}`)
			case "/openapi/v1/gpt-direct/card-products":
				fmt.Fprint(w, `{"code":0,"data":[
					{"product_code":"P_ONE_A","issuer":"one","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true},
					{"product_code":"P_ONE_B","issuer":"one","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true},
					{"product_code":"P_TWO_A","issuer":"two","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true}
				]}`)
			case "/openapi/v1/gpt-direct/card-rules":
				fmt.Fprint(w, `{"code":0,"data":{"product":"gpt","select_priority":[]}}`)
			case "/openapi/v1/cards/open":
				var body cardplatform.OpenCardRequest
				_ = json.NewDecoder(req.Body).Decode(&body)
				openKeys = append(openKeys, req.Header.Get("Idempotency-Key"))
				openProducts = append(openProducts, body.ProductCode)
				if body.ProductCode == "P_ONE_A" {
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, `{"code":503,"error_code":"channel_unavailable","msg":"渠道暂时不可用"}`)
					return
				}
				fmt.Fprint(w, `{"code":0,"data":{"id":704,"product_code":"P_TWO_A","issuer":"two","status":"ACTIVE"}}`)
			case "/openapi/v1/cards/704/remark":
				fmt.Fprint(w, `{"code":0,"msg":"已保存"}`)
			case "/openapi/v1/gpt-direct/cdks/redeem":
				var body cardplatform.OwnerCDKRedeemRequest
				_ = json.NewDecoder(req.Body).Decode(&body)
				redeemCardID = body.CardID
				fmt.Fprint(w, `{"code":0,"data":{"order":{"order_id":102,"card_id":704}}}`)
			default:
				t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		})
		_ = postJSONWithDevice(r, "/preview", `{"code":"CDK-FO"}`, "dev-fo")
		w := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-failover","preflight_token":"pre-fo"}`, "dev-fo")
		if w.Code != http.StatusOK || redeemCardID != 704 {
			t.Fatalf("expected failover success on 704, got %d %s card=%d", w.Code, w.Body, redeemCardID)
		}
		if len(openProducts) != 2 || openProducts[0] != "P_ONE_A" || openProducts[1] != "P_TWO_A" {
			t.Fatalf("expected issuer one skipped after 503, got %v", openProducts)
		}
		if openKeys[0] == openKeys[1] {
			t.Fatalf("expected distinct Idempotency-Key per product, got %v", openKeys)
		}
	})

	t.Run("insufficient_balance stops immediately with 503", func(t *testing.T) {
		var openCalls int
		r := setupGPTRemarkTestEnv(t, func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch req.URL.Path {
			case "/api/v1/cdk/preview":
				fmt.Fprint(w, `{"code":0,"data":{"redemption_token":"tok-insuff","product":"gpt","plan":"plus"}}`)
			case "/openapi/v1/cards":
				fmt.Fprint(w, `{"code":0,"data":{"total":0,"list":[]}}`)
			case "/openapi/v1/products":
				fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P1","issuer":"one","min_amount":10},{"product_code":"P2","issuer":"two","min_amount":10}]}`)
			case "/openapi/v1/gpt-direct/card-products":
				fmt.Fprint(w, `{"code":0,"data":[{"product_code":"P1","issuer":"one","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true},{"product_code":"P2","issuer":"two","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true}]}`)
			case "/openapi/v1/gpt-direct/card-rules":
				fmt.Fprint(w, `{"code":0,"data":{"product":"gpt","select_priority":[]}}`)
			case "/openapi/v1/cards/open":
				openCalls++
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"code":400,"error_code":"insufficient_balance","msg":"余额不足"}`)
			default:
				t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		})
		_ = postJSONWithDevice(r, "/preview", `{"code":"CDK-BAL"}`, "dev-bal")
		w := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-insuff","preflight_token":"pre-bal"}`, "dev-bal")
		if w.Code != http.StatusServiceUnavailable || openCalls != 1 {
			t.Fatalf("expected immediate 503 with 1 open call, got code=%d body=%s openCalls=%d", w.Code, w.Body, openCalls)
		}
	})
}

func TestGPTAutoOpenDisabledOrAlreadyLockedDoesNotOpenCard(t *testing.T) {
	t.Run("GPT_REDEEM_AUTO_OPEN=0 returns 409 without opening card", func(t *testing.T) {
		t.Setenv(restrictedCDKAutoOpenEnv, "0")
		var openCalled bool
		r := setupGPTRemarkTestEnv(t, func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch req.URL.Path {
			case "/api/v1/cdk/preview":
				fmt.Fprint(w, `{"code":0,"data":{"redemption_token":"tok-no-open","product":"gpt","plan":"plus"}}`)
			case "/openapi/v1/cards":
				fmt.Fprint(w, `{"code":0,"data":{"total":0,"list":[]}}`)
			case "/openapi/v1/cards/open":
				openCalled = true
				w.WriteHeader(http.StatusInternalServerError)
			default:
				t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		})
		_ = postJSONWithDevice(r, "/preview", `{"code":"CDK-NOOPEN"}`, "dev-no")
		w := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-no-open","preflight_token":"pre-no"}`, "dev-no")
		if w.Code != http.StatusConflict || openCalled {
			t.Fatalf("expected 409 without open call, got code=%d body=%s openCalled=%v", w.Code, w.Body, openCalled)
		}
	})

	t.Run("already locked session never opens a new card", func(t *testing.T) {
		var openCalled bool
		r := setupGPTRemarkTestEnv(t, func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch req.URL.Path {
			case "/api/v1/cdk/preview":
				fmt.Fprint(w, `{"code":0,"data":{"redemption_token":"tok-locked","product":"gpt","plan":"plus"}}`)
			case "/openapi/v1/cards":
				// Locked card 555 is no longer in GPT-remarked active inventory.
				fmt.Fprint(w, `{"code":0,"data":{"total":0,"list":[]}}`)
			case "/openapi/v1/cards/open":
				openCalled = true
				w.WriteHeader(http.StatusInternalServerError)
			default:
				t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		})
		_ = postJSONWithDevice(r, "/preview", `{"code":"CDK-LOCKED"}`, "dev-lk")
		if _, err := db.LockCDKOwnerCard(context.Background(), ownerDigest("tok-locked"), ownerDigest("dev-lk"), ownerDigest("pre-lk"), 555, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		w := postJSONWithDevice(r, "/redeem", `{"redemption_token":"tok-locked","preflight_token":"pre-lk"}`, "dev-lk")
		if w.Code != http.StatusConflict || openCalled {
			t.Fatalf("expected 409 without opening new card for locked session, got code=%d body=%s openCalled=%v", w.Code, w.Body, openCalled)
		}
	})
}
