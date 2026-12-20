package handler

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tuzi/cdk-recharge-system/internal/cardplatform"
	"github.com/tuzi/cdk-recharge-system/internal/db"
)

const (
	restrictedCDKRemarkEnv          = "GPT_REDEEM_CARD_REMARK"
	restrictedCDKAutoOpenEnv        = "GPT_REDEEM_AUTO_OPEN"
	restrictedCDKAutoOpenProductEnv = "GPT_REDEEM_AUTO_OPEN_PRODUCT"
	restrictedCDKAutoOpenAmountEnv  = "GPT_REDEEM_AUTO_OPEN_AMOUNT"
)

var (
	gptCardOpenMu   sync.Mutex
	resolveCDKOwner = configuredCDKOwner
)

type ownerCDKPreview struct {
	Token   string    `json:"redemption_token"`
	Product string    `json:"product"`
	Plan    string    `json:"plan"`
	Expires time.Time `json:"expires_at"`
}

func ownerDigest(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:])
}

func ownerProduct(product, plan string) string {
	product = strings.ToLower(strings.TrimSpace(product))
	if product == "chatgpt" {
		return "gpt"
	}
	if cardplatform.IsDirectProduct(product) {
		return product
	}
	if product != "" {
		return ""
	}
	prefix, _, prefixed := strings.Cut(strings.ToLower(strings.TrimSpace(plan)), "_")
	if prefixed && cardplatform.IsDirectProduct(prefix) {
		return prefix
	}
	// Legacy ChatGPT previews can omit the product. Ambiguous plans must
	// take the restricted path so a missing field never bypasses the rule.
	return "gpt"
}

func rememberOwnerPreview(ctx context.Context, raw json.RawMessage, device string) error {
	return rememberOwnerPreviewForCode(ctx, "", raw, device)
}

func rememberOwnerPreviewForCode(ctx context.Context, code string, raw json.RawMessage, device string) error {
	var outer struct {
		Code *int            `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return err
	}
	if outer.Code != nil && *outer.Code != 0 {
		return nil
	}
	payload := raw
	if len(outer.Data) != 0 {
		payload = outer.Data
	}
	var preview ownerCDKPreview
	if err := json.Unmarshal(payload, &preview); err != nil {
		return err
	}
	product := ownerProduct(preview.Product, preview.Plan)
	if preview.Token == "" || preview.Plan == "" || product == "" {
		return errors.New("preview missing owner card selection metadata")
	}
	now := time.Now()
	expires := now.Add(15 * time.Minute)
	if !preview.Expires.IsZero() && preview.Expires.Before(expires) {
		expires = preview.Expires
	}
	if !expires.After(now) {
		return errors.New("preview already expired")
	}
	codeDigest := ""
	if norm := strings.ToUpper(strings.TrimSpace(code)); norm != "" {
		codeDigest = ownerDigest(norm)
	}
	return db.SaveCDKOwnerPreviewWithCode(ctx, ownerDigest(preview.Token), ownerDigest(device), codeDigest, product, preview.Plan, expires.Unix(), now.Unix())
}

func rememberOwnerPreflight(ctx context.Context, redemptionToken, device, preflightToken string) {
	redemptionToken = strings.TrimSpace(redemptionToken)
	preflightToken = strings.TrimSpace(preflightToken)
	if redemptionToken == "" || preflightToken == "" || db.DB == nil {
		return
	}
	if err := db.SaveCDKOwnerVerifiedPreflight(ctx, ownerDigest(redemptionToken), ownerDigest(device), ownerDigest(preflightToken), time.Now().Unix()); err != nil {
		log.Printf("[cdk-preflight] save verified preflight failed: %v", err)
	}
}

func autoOpenGPTCardEnabled() bool {
	if raw, ok := os.LookupEnv(restrictedCDKAutoOpenEnv); ok {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "":
		case "0", "false", "no", "off":
			return false
		case "1", "true", "yes", "on":
			return true
		}
	}
	if db.DB != nil {
		policy := loadSiteRedeemPolicy()
		if policy.Enabled && !policy.AutoOpenWhenNoCard {
			return false
		}
	}
	return true
}

func sanitizeOpenKeyPart(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') ||
			ch == '.' || ch == '_' || ch == ':' || ch == '-' {
			b.WriteByte(ch)
		}
	}
	if b.Len() == 0 {
		return "card"
	}
	return b.String()
}

func autoOpenInitAmount(p cardplatform.ProductInfo) (float64, bool) {
	amt := p.MinAmount
	if raw := strings.TrimSpace(os.Getenv(restrictedCDKAutoOpenAmountEnv)); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v > amt {
			amt = v
		}
	}
	if amt < 1.0 {
		amt = 1.0
	}
	amt = math.Round(amt*100) / 100
	if p.MaxAmount > 0 && amt > p.MaxAmount {
		return 0, false
	}
	return amt, true
}

func gptProAutoOpenRemark(baseRemark, plan string) (string, bool) {
	prefix := strings.ToLower(strings.TrimSpace(baseRemark))
	if prefix == "" {
		return "", false
	}
	p := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(plan)), "gpt_")
	switch p {
	case "pro_5x", "pro5x", "pro100", "pro_lite", "prolite":
		return prefix + "-pro100", true
	case "pro_20x", "pro20x", "pro200", "pro":
		return prefix + "-pro200", true
	case "pro_50x", "pro50x", "pro500", "pro_max", "promax":
		return prefix + "-pro500", true
	case "pro_5x_renew", "pro5x_renew", "pro100_renew":
		return prefix + "-pro100-renew", true
	case "pro_20x_renew", "pro20x_renew", "pro200_renew":
		return prefix + "-pro200-renew", true
	case "pro_50x_renew", "pro50x_renew", "pro500_renew":
		return prefix + "-pro500-renew", true
	}
	if strings.HasPrefix(p, "pro_") {
		return prefix + "-" + strings.ReplaceAll(p, "_", "-"), true
	}
	return "", false
}

func isDedicatedGPTProRemark(baseRemark, cardRemark string) bool {
	prefix := strings.ToLower(strings.TrimSpace(baseRemark))
	return prefix != "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(cardRemark)), prefix+"-pro")
}

func loadAllowedGPTCards(ctx context.Context, owner *cardplatform.Client, baseRemark string, allowDedicatedProCards bool) (map[int64]bool, int, string) {
	cardRemarks, err := owner.ActiveCardRemarksWithPrefix(ctx, baseRemark)
	if err != nil {
		return nil, http.StatusBadGateway, "暂时无法核对 GPT 用卡名单，请稍后重试。"
	}
	allowed := make(map[int64]bool, len(cardRemarks))
	for id, r := range cardRemarks {
		if !allowDedicatedProCards && isDedicatedGPTProRemark(baseRemark, r) {
			continue
		}
		allowed[id] = true
	}
	blocked, err := db.ListActiveBlockedCardIDs()
	if err != nil {
		return nil, http.StatusServiceUnavailable, "暂时无法核对 GPT 用卡名单，请稍后重试。"
	}
	for _, id := range blocked {
		delete(allowed, id)
	}
	return allowed, 0, ""
}

func openAndTagGPTCard(ctx context.Context, owner *cardplatform.Client, remark, tokenHash string) (int64, int, string) {
	policy := defaultSiteRedeemPolicy()
	if db.DB != nil {
		policy = loadSiteRedeemPolicy()
	}
	firstName := strings.TrimSpace(policy.HolderFirst)
	if firstName == "" {
		firstName = "GPT"
	}
	lastName := strings.TrimSpace(policy.HolderLast)
	if lastName == "" {
		lastName = "Direct"
	}

	var preferred []string
	strictOnly := false
	if envProd := strings.TrimSpace(os.Getenv(restrictedCDKAutoOpenProductEnv)); envProd != "" {
		preferred = []string{envProd}
		strictOnly = true
	} else {
		if code := strings.TrimSpace(policy.ProductCode); code != "" {
			preferred = append(preferred, code)
		}
		if db.DB != nil {
			if rules, err := db.GetCardSelectionRules(); err == nil {
				for _, r := range rules {
					if r.Enabled && strings.TrimSpace(r.PlanKey) != "" {
						preferred = append(preferred, r.PlanKey)
					}
				}
			}
		}
	}

	candidates, err := owner.ResolveAutoOpenGPTProducts(ctx, preferred, strictOnly)
	if err != nil {
		return 0, http.StatusBadGateway, "暂时无法获取可自动开卡的产品列表，请稍后重试。"
	}
	if len(candidates) == 0 {
		return 0, http.StatusConflict, "当前没有可用的 GPT 专用卡，且没有支持自动开卡的卡产品。"
	}

	failedIssuers := make(map[string]bool)
	attemptedOpen := false
	for _, p := range candidates {
		issuerKey := strings.ToLower(strings.TrimSpace(p.Issuer))
		if issuerKey != "" && failedIssuers[issuerKey] {
			continue
		}
		initAmount, ok := autoOpenInitAmount(p)
		if !ok {
			continue
		}
		attemptedOpen = true
		idemKey := "bobi-gpt-open-" + tokenHash[:32] + "-" + sanitizeOpenKeyPart(p.ProductCode)
		if len(idemKey) > 80 {
			idemKey = idemKey[:80]
		}
		opened, err := owner.OpenCard(ctx, idemKey, cardplatform.OpenCardRequest{
			ProductCode: p.ProductCode,
			FirstName:   firstName,
			LastName:    lastName,
			InitAmount:  initAmount,
		})
		if err != nil {
			var apiErr *cardplatform.APIError
			if errors.As(err, &apiErr) {
				if apiErr.ErrorCode == "channel_unavailable" || apiErr.HTTPStatus == http.StatusServiceUnavailable {
					if issuerKey != "" {
						failedIssuers[issuerKey] = true
					}
					continue
				}
				if apiErr.ErrorCode == "insufficient_balance" {
					return 0, http.StatusServiceUnavailable, "账户可用余额不足，自动开新卡失败，请联系管理员充值。"
				}
			}
			return 0, http.StatusBadGateway, "自动开新卡失败，请稍后重试。"
		}
		if err := owner.SetCardRemark(ctx, opened.ID, remark); err != nil {
			log.Printf("[gpt-auto-open] set remark failed card_id=%d: %v", opened.ID, err)
			return 0, http.StatusBadGateway, "已自动开卡但设置 GPT 备注失败，请稍后重试。"
		}
		db.WriteAudit("system", "gpt_auto_open_card", fmt.Sprintf("card_id=%d product=%s init_amount=%.2f remark=%s", opened.ID, p.ProductCode, initAmount, remark), "")
		return opened.ID, 0, ""
	}
	if !attemptedOpen {
		return 0, http.StatusConflict, "当前没有可用的 GPT 专用卡，且没有支持自动开卡的卡产品。"
	}
	return 0, http.StatusServiceUnavailable, "当前发卡渠道暂不可用，自动开新卡失败，请稍后重试。"
}

func pickOrAutoOpenGPTCard(ctx context.Context, owner *cardplatform.Client, plan, baseRemark, tokenHash string) (int64, map[int64]bool, int, string) {
	gptCardOpenMu.Lock()
	defer gptCardOpenMu.Unlock()

	allowed, status, msg := loadAllowedGPTCards(ctx, owner, baseRemark, false)
	if status != 0 {
		return 0, nil, status, msg
	}
	var card int64
	if len(allowed) > 0 {
		var err error
		card, err = owner.PickExistingGPTCard(ctx, plan, allowed)
		if err != nil {
			return 0, nil, http.StatusBadGateway, "卡网选卡预览暂不可用，请稍后重试。"
		}
	}
	if card == 0 {
		newCardID, openStatus, openMsg := openAndTagGPTCard(ctx, owner, baseRemark, tokenHash)
		if openStatus != 0 {
			return 0, nil, openStatus, openMsg
		}
		card = newCardID
		allowed[card] = true
	}
	return card, allowed, 0, ""
}

func redeemByGPTRemark(c *gin.Context, body map[string]any) bool {
	remark := strings.TrimSpace(os.Getenv(restrictedCDKRemarkEnv))
	if remark == "" {
		return false
	}
	c.Header("Cache-Control", "no-store")
	token := str(body["redemption_token"])
	device := deviceFrom(c)
	tokenHash, deviceHash := ownerDigest(token), ownerDigest(device)
	ctx := c.Request.Context()
	session, err := db.LoadCDKOwnerSession(ctx, tokenHash, deviceHash, time.Now().Unix())
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "请重新验证卡密，再提交兑换。"})
		return true
	}
	if session.Product != "gpt" {
		return false
	}
	preflight := str(body["preflight_token"])
	if preflight == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先完成 ChatGPT 账号预检。"})
		return true
	}
	owner, err := resolveCDKOwner()
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "ChatGPT 兑换暂不可用，请稍后重试。"})
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	proRemark, forceNewCard := gptProAutoOpenRemark(remark, session.Plan)
	preflightHash := ownerDigest(preflight)
	if session.VerifiedPreflightDigest == "" ||
		subtle.ConstantTimeCompare([]byte(session.VerifiedPreflightDigest), []byte(preflightHash)) != 1 {
		c.JSON(http.StatusConflict, gin.H{"error": "请先完成 ChatGPT 账号预检，再提交兑换。"})
		return true
	}
	var allowed map[int64]bool
	if forceNewCard && session.CardID == 0 {
		gptCardOpenMu.Lock()
		var existingCardID int64
		if session.CodeDigest != "" {
			var lookupErr error
			existingCardID, lookupErr = db.LookupCDKOwnerCodeCard(ctx, session.CodeDigest)
			if lookupErr != nil {
				gptCardOpenMu.Unlock()
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "暂时无法核对卡密已分配卡片，请稍后重试。"})
				return true
			}
		}
		if existingCardID > 0 {
			gptCardOpenMu.Unlock()
			var status int
			var msg string
			allowed, status, msg = loadAllowedGPTCards(ctx, owner, remark, true)
			if status != 0 {
				c.JSON(status, gin.H{"error": msg})
				return true
			}
			if !allowed[existingCardID] {
				c.JSON(http.StatusConflict, gin.H{"error": "该卡密已分配过专用卡，请联系管理员核对后再试。"})
				return true
			}
			session, err = db.LockCDKOwnerCard(ctx, tokenHash, deviceHash, preflightHash, existingCardID, time.Now().Unix())
			if err != nil {
				c.JSON(http.StatusConflict, gin.H{"error": "请重新验证卡密，再提交兑换。"})
				return true
			}
		} else {
			if !autoOpenGPTCardEnabled() {
				gptCardOpenMu.Unlock()
				c.JSON(http.StatusConflict, gin.H{"error": "当前 Pro 套餐需要自动开新卡，但自动开卡已关闭，兑换已暂停。"})
				return true
			}
			idemSeed := tokenHash
			if session.CodeDigest != "" {
				idemSeed = "code-" + session.CodeDigest
			}
			newCardID, openStatus, openMsg := openAndTagGPTCard(ctx, owner, proRemark, idemSeed)
			if openStatus != 0 {
				gptCardOpenMu.Unlock()
				c.JSON(openStatus, gin.H{"error": openMsg})
				return true
			}
			if session.CodeDigest != "" {
				if recErr := db.RecordCDKOwnerCodeCard(ctx, session.CodeDigest, session.Plan, newCardID, time.Now().Unix()); recErr != nil {
					log.Printf("[gpt-auto-open] record code card failed card_id=%d: %v", newCardID, recErr)
				}
			}
			gptCardOpenMu.Unlock()
			session, err = db.LockCDKOwnerCard(ctx, tokenHash, deviceHash, preflightHash, newCardID, time.Now().Unix())
			if err != nil {
				c.JSON(http.StatusConflict, gin.H{"error": "请重新验证卡密，再提交兑换。"})
				return true
			}
			allowed = map[int64]bool{newCardID: true}
		}
	} else {
		var status int
		var msg string
		allowed, status, msg = loadAllowedGPTCards(ctx, owner, remark, forceNewCard)
		if status != 0 {
			c.JSON(status, gin.H{"error": msg})
			return true
		}
		if session.CardID == 0 {
			var card int64
			if len(allowed) > 0 {
				card, err = owner.PickExistingGPTCard(ctx, session.Plan, allowed)
				if err != nil {
					c.JSON(http.StatusBadGateway, gin.H{"error": "卡网选卡预览暂不可用，请稍后重试。"})
					return true
				}
			}
			if card == 0 && autoOpenGPTCardEnabled() {
				var openStatus int
				var openMsg string
				card, allowed, openStatus, openMsg = pickOrAutoOpenGPTCard(ctx, owner, session.Plan, remark, tokenHash)
				if openStatus != 0 {
					c.JSON(openStatus, gin.H{"error": openMsg})
					return true
				}
			}
			if card > 0 {
				session, err = db.LockCDKOwnerCard(ctx, tokenHash, deviceHash, preflightHash, card, time.Now().Unix())
				if err != nil {
					c.JSON(http.StatusConflict, gin.H{"error": "请重新验证卡密，再提交兑换。"})
					return true
				}
			}
		}
	}
	if !allowed[session.CardID] {
		c.JSON(http.StatusConflict, gin.H{"error": "当前没有可用的 GPT 专用卡，兑换已暂停。"})
		return true
	}
	if session.PreflightDigest != preflightHash {
		c.JSON(http.StatusConflict, gin.H{"error": "已为此卡密提交过兑换，请先查询原订单结果。"})
		return true
	}
	redeemStatus, raw, err := owner.OwnerCDKRedeem(ctx, cardplatform.OwnerCDKRedeemRequest{
		RedemptionToken: token, PreflightToken: preflight, ClientRequestID: "bobi-gpt-" + tokenHash[:40], CardID: session.CardID,
	}, device)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "兑换结果待确认，请查询原订单，避免重复提交。"})
		return true
	}
	proxyPublicJSON(c, redeemStatus, raw)
	return true
}
