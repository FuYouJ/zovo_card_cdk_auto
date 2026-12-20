package cardplatform

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestGPTCardSelectionCannotUseUnmarkedCard(t *testing.T) {
	var selected int64
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "private-owner-test-key" {
			t.Error("missing server-only authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/openapi/v1/cards":
			q := r.URL.Query()
			if q.Get("remark") != "GPT" || q.Get("status") != "ACTIVE" || q.Get("archived") != "0" {
				t.Error("inventory was not narrowed")
			}
			fmt.Fprint(w, `{"code":0,"data":{"total":5,"list":[{"id":11,"remark":"gpt备用","status":"ACTIVE"},{"id":12,"remark":"GPT","status":"ACTIVE"},{"id":3,"remark":"customer GPT","status":"ACTIVE"},{"id":4,"remark":" GpT-01 ","status":"ACTIVE"},{"id":5,"remark":"GPT","status":"FROZEN"}]}}`)
		case "/openapi/v1/gpt-direct/card-pool/schedule":
			q := r.URL.Query()
			if q.Get("product") != "gpt" || q.Get("plan") != "go" || q.Get("card_mode") != "auto_existing" {
				t.Error("incorrect plan scheduling request")
			}
			fmt.Fprint(w, `{"code":0,"data":{"candidates":[{"card_id":3,"rank":1,"skip":false},{"card_id":11,"rank":2,"skip":true},{"card_id":4,"rank":3,"skip":false},{"card_id":5,"rank":4,"skip":false},{"card_id":12,"rank":5,"skip":false}]}}`)
		case "/openapi/v1/gpt-direct/cdks/redeem":
			if r.Header.Get("X-Redemption-Device") != "same-device" {
				t.Error("device was not preserved")
			}
			var body OwnerCDKRedeemRequest
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				t.Error("malformed request")
			}
			selected = body.CardID
			fmt.Fprint(w, `{"code":0,"data":{"order":{"order_id":7}}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer app.Close()
	ctx := context.Background()
	client := New(Config{SiteBase: app.URL, APIKey: "private-owner-test-key"})
	allowed, err := client.ActiveCardsWithRemarkPrefix(ctx, "GPT")
	if err != nil || len(allowed) != 3 || !allowed[4] || !allowed[11] || !allowed[12] {
		t.Fatal("case-insensitive remark prefix filtering failed", err)
	}
	pick, err := client.PickExistingGPTCard(ctx, "go", allowed)
	if err != nil || pick != 4 {
		t.Fatalf("wrong eligible card: %d %v", pick, err)
	}
	if code, _, err := client.OwnerCDKRedeem(ctx, OwnerCDKRedeemRequest{CardID: pick}, "same-device"); err != nil || code != 200 || selected != 4 {
		t.Fatal("owner redemption did not lock the approved card", err)
	}
	delete(allowed, 4)
	delete(allowed, 12)
	if pick, err := client.PickExistingGPTCard(ctx, "go", allowed); err != nil || pick != 0 {
		t.Fatal("a skipped candidate must not be used", err)
	}
	if _, _, err := client.OwnerCDKRedeem(ctx, OwnerCDKRedeemRequest{}, "same-device"); err == nil {
		t.Fatal("owner redemption must reject fallback selection")
	}
}

func TestOpenCardAndSetCardRemark(t *testing.T) {
	var openReq OpenCardRequest
	var gotIdemKey string
	var remarkBody map[string]string

	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-API-Key") != "owner-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/openapi/v1/cards/open":
			gotIdemKey = r.Header.Get("Idempotency-Key")
			if err := json.NewDecoder(r.Body).Decode(&openReq); err != nil {
				t.Fatal(err)
			}
			fmt.Fprint(w, `{"code":0,"data":{"id":998,"product_code":"P5378OX","issuer":"one","status":"ACTIVE"}}`)
		case r.Method == http.MethodPut && r.URL.Path == "/openapi/v1/cards/998/remark":
			if err := json.NewDecoder(r.Body).Decode(&remarkBody); err != nil {
				t.Fatal(err)
			}
			fmt.Fprint(w, `{"code":0,"msg":"已保存"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer app.Close()

	client := New(Config{SiteBase: app.URL, APIKey: "owner-key"})
	opened, err := client.OpenCard(context.Background(), "open-idem-1", OpenCardRequest{
		ProductCode: "P5378OX",
		FirstName:   "GPT",
		LastName:    "Direct",
		InitAmount:  10,
	})
	if err != nil {
		t.Fatalf("OpenCard failed: %v", err)
	}
	if opened.ID != 998 || gotIdemKey != "open-idem-1" || openReq.ProductCode != "P5378OX" || openReq.InitAmount != 10 {
		t.Fatalf("unexpected open result=%+v req=%+v idem=%q", opened, openReq, gotIdemKey)
	}
	if err := client.SetCardRemark(context.Background(), 998, " GPT "); err != nil {
		t.Fatalf("SetCardRemark failed: %v", err)
	}
	if remarkBody["remark"] != "GPT" {
		t.Fatalf("unexpected remark payload: %+v", remarkBody)
	}
}

func TestResolveAutoOpenGPTProductsPriorityAndEligibility(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/openapi/v1/products":
			fmt.Fprint(w, `{"code":0,"data":[
				{"product_code":"P_DISABLED","issuer":"one","min_amount":5,"max_amount":500},
				{"product_code":"P_NO_AUTO","issuer":"one","min_amount":5,"max_amount":500},
				{"product_code":"P_SUSPENDED","issuer":"one","min_amount":5,"max_amount":500,"suspended_at":"2026-12-01T00:00:00Z"},
				{"product_code":"P_REMAIN","issuer":"three","bin":"400001","min_amount":15,"max_amount":500,"google_chatgpt_blocked":false},
				{"product_code":"P_RULE_BIN","issuer":"two","bin":"455555","min_amount":12,"max_amount":500,"google_chatgpt_blocked":true},
				{"product_code":"P_PREF","issuer":"one","bin":"537872","min_amount":10,"max_amount":500,"google_chatgpt_blocked":true}
			]}`)
		case "/openapi/v1/gpt-direct/card-products":
			fmt.Fprint(w, `{"code":0,"data":[
				{"product_code":"P_DISABLED","issuer":"one","bin":"111111","enabled":false,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":false},
				{"product_code":"P_NO_AUTO","issuer":"one","bin":"222222","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":false,"usable":true},
				{"product_code":"P_REMAIN","issuer":"three","bin":"400001","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true},
				{"product_code":"P_RULE_BIN","issuer":"two","bin":"455555","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true},
				{"product_code":"P_PREF","issuer":"one","bin":"537872","enabled":true,"suspended":false,"channel_open":true,"auto_open_allowed":true,"usable":true}
			]}`)
		case "/openapi/v1/gpt-direct/card-rules":
			fmt.Fprint(w, `{"code":0,"data":{"product":"gpt","select_priority":[
				{"issuer":"two","segment_type":"bin","segment_key":"455555"},
				{"issuer":"one","segment_type":"product","segment_key":"P_NO_AUTO"}
			]}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer app.Close()

	client := New(Config{SiteBase: app.URL, APIKey: "owner-key"})
	got, err := client.ResolveAutoOpenGPTProducts(context.Background(), []string{"P_PREF"}, false)
	if err != nil {
		t.Fatalf("ResolveAutoOpenGPTProducts failed: %v", err)
	}
	var codes []string
	for _, p := range got {
		codes = append(codes, p.ProductCode)
	}
	want := []string{"P_PREF", "P_RULE_BIN", "P_REMAIN"}
	if !reflect.DeepEqual(codes, want) {
		t.Fatalf("product order = %v, want %v", codes, want)
	}

	strictGot, err := client.ResolveAutoOpenGPTProducts(context.Background(), []string{"P_PREF"}, true)
	if err != nil {
		t.Fatalf("strict ResolveAutoOpenGPTProducts failed: %v", err)
	}
	if len(strictGot) != 1 || strictGot[0].ProductCode != "P_PREF" {
		t.Fatalf("strict result = %+v", strictGot)
	}
}

func TestActiveCardRemarksWithPrefix(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/openapi/v1/cards" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"total":5,"list":[
			{"id":1,"remark":" GPT ","status":"ACTIVE"},
			{"id":2,"remark":"gpt-pro100","status":"ACTIVE"},
			{"id":3,"remark":" GpT-01 ","status":"ACTIVE"},
			{"id":4,"remark":"other gpt","status":"ACTIVE"},
			{"id":5,"remark":"gpt-pro200","status":"FROZEN"}
		]}}`)
	}))
	defer app.Close()

	client := New(Config{SiteBase: app.URL, APIKey: "owner-key"})
	remarks, err := client.ActiveCardRemarksWithPrefix(context.Background(), "GPT")
	if err != nil {
		t.Fatalf("ActiveCardRemarksWithPrefix failed: %v", err)
	}
	want := map[int64]string{
		1: "GPT",
		2: "gpt-pro100",
		3: "GpT-01",
	}
	if !reflect.DeepEqual(remarks, want) {
		t.Fatalf("remarks = %+v, want %+v", remarks, want)
	}
}
