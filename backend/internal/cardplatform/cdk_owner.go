package cardplatform

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (c *Client) ActiveCardRemarksWithPrefix(ctx context.Context, prefix string) (map[int64]string, error) {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return nil, errors.New("owner card remark prefix is empty")
	}
	lowerPrefix := strings.ToLower(prefix)
	const pageSize = 100
	cards := make(map[int64]string)
	seen := make(map[int64]bool)
	for page := 1; page <= 100; page++ {
		query := url.Values{
			"status": {"ACTIVE"}, "archived": {"0"}, "remark": {prefix},
			"page": {strconv.Itoa(page)}, "page_size": {strconv.Itoa(pageSize)},
		}
		raw, err := c.doOpenAPI(ctx, http.MethodGet, "/cards?"+query.Encode(), nil, "")
		if err != nil {
			return nil, err
		}
		var data struct {
			Total *int `json:"total"`
			List  []struct {
				ID     int64  `json:"id"`
				Remark string `json:"remark"`
				Status string `json:"status"`
			} `json:"list"`
		}
		if json.Unmarshal(raw, &data) != nil || data.Total == nil || *data.Total < 0 {
			return nil, errors.New("invalid owner card inventory")
		}
		for _, item := range data.List {
			if item.ID <= 0 || seen[item.ID] {
				return nil, errors.New("inconsistent owner card inventory")
			}
			seen[item.ID] = true
			trimmedRemark := strings.TrimSpace(item.Remark)
			if item.Status == "ACTIVE" && strings.HasPrefix(strings.ToLower(trimmedRemark), lowerPrefix) {
				cards[item.ID] = trimmedRemark
			}
		}
		if len(seen) == *data.Total {
			return cards, nil
		}
		if len(data.List) == 0 || len(seen) > *data.Total {
			break
		}
	}
	return nil, errors.New("owner card inventory incomplete")
}

func (c *Client) ActiveCardsWithRemarkPrefix(ctx context.Context, prefix string) (map[int64]bool, error) {
	remarks, err := c.ActiveCardRemarksWithPrefix(ctx, prefix)
	if err != nil {
		return nil, err
	}
	cards := make(map[int64]bool, len(remarks))
	for id := range remarks {
		cards[id] = true
	}
	return cards, nil
}

func (c *Client) PickExistingGPTCard(ctx context.Context, plan string, allowed map[int64]bool) (int64, error) {
	query := url.Values{"product": {"gpt"}, "plan": {plan}, "card_mode": {"auto_existing"}}
	raw, err := c.doOpenAPI(ctx, http.MethodGet, "/gpt-direct/card-pool/schedule?"+query.Encode(), nil, "")
	if err != nil {
		return 0, err
	}
	var data struct {
		Candidates []struct {
			ID   int64 `json:"card_id"`
			Rank int   `json:"rank"`
			Skip *bool `json:"skip"`
		} `json:"candidates"`
	}
	if json.Unmarshal(raw, &data) != nil || data.Candidates == nil {
		return 0, errors.New("invalid owner card schedule")
	}
	var id int64
	var rank int
	for _, card := range data.Candidates {
		if allowed[card.ID] && card.Skip != nil && !*card.Skip && card.Rank > 0 && (id == 0 || card.Rank < rank) {
			id, rank = card.ID, card.Rank
		}
	}
	return id, nil
}

type OwnerCDKRedeemRequest struct {
	RedemptionToken string `json:"redemption_token"`
	PreflightToken  string `json:"preflight_token"`
	ClientRequestID string `json:"client_request_id"`
	CardID          int64  `json:"card_id"`
}

func (c *Client) OwnerCDKRedeem(ctx context.Context, body OwnerCDKRedeemRequest, device string) (int, json.RawMessage, error) {
	if body.CardID <= 0 || c.cfg.APIKey == "" {
		return 0, nil, errors.New("owner redemption needs an explicit card")
	}
	return c.doCDK(ctx, http.MethodPost, c.cfg.OpenAPIBase()+"/gpt-direct/cdks/redeem", body, device, c.cfg.APIKey)
}

type OpenCardRequest struct {
	ProductCode string  `json:"product_code"`
	FirstName   string  `json:"first_name"`
	LastName    string  `json:"last_name"`
	InitAmount  float64 `json:"init_amount"`
}

type OpenedCard struct {
	ID          int64  `json:"id"`
	ProductCode string `json:"product_code"`
	Issuer      string `json:"issuer"`
	Status      string `json:"status"`
}

func (c *Client) OpenCard(ctx context.Context, idempotencyKey string, req OpenCardRequest) (OpenedCard, error) {
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	req.ProductCode = strings.TrimSpace(req.ProductCode)
	req.FirstName = strings.TrimSpace(req.FirstName)
	req.LastName = strings.TrimSpace(req.LastName)
	if idempotencyKey == "" || req.ProductCode == "" || req.FirstName == "" || req.LastName == "" || req.InitAmount <= 0 {
		return OpenedCard{}, errors.New("invalid open card parameters")
	}
	raw, err := c.doOpenAPI(ctx, http.MethodPost, "/cards/open", req, idempotencyKey)
	if err != nil {
		return OpenedCard{}, err
	}
	var out OpenedCard
	if err := json.Unmarshal(raw, &out); err != nil {
		return OpenedCard{}, err
	}
	if out.ID <= 0 {
		return OpenedCard{}, errors.New("invalid opened card response")
	}
	return out, nil
}

func (c *Client) SetCardRemark(ctx context.Context, cardID int64, remark string) error {
	if cardID <= 0 {
		return errors.New("invalid card id")
	}
	_, err := c.doOpenAPI(ctx, http.MethodPut, "/cards/"+strconv.FormatInt(cardID, 10)+"/remark", map[string]string{
		"remark": strings.TrimSpace(remark),
	}, "")
	return err
}

func (c *Client) ResolveAutoOpenGPTProducts(ctx context.Context, preferredCodes []string, strictPreferredOnly bool) ([]ProductInfo, error) {
	products, err := c.GetProducts(ctx)
	if err != nil {
		return nil, err
	}
	openable := make(map[string]ProductInfo, len(products))
	openableOrder := make([]ProductInfo, 0, len(products))
	for _, p := range products {
		code := strings.TrimSpace(p.ProductCode)
		if code == "" || strings.TrimSpace(p.SuspendedAt) != "" {
			continue
		}
		p.ProductCode = code
		key := strings.ToUpper(code)
		if _, exists := openable[key]; !exists {
			openable[key] = p
			openableOrder = append(openableOrder, p)
		}
	}

	eligible := make(map[string]ProductInfo, len(openable))
	eligibleOrder := make([]ProductInfo, 0, len(openableOrder))
	directProducts, err := c.GetDirectCardProducts(ctx)
	if err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusNotFound {
			return nil, err
		}
		for _, p := range openableOrder {
			key := strings.ToUpper(p.ProductCode)
			eligible[key] = p
			eligibleOrder = append(eligibleOrder, p)
		}
	} else {
		for _, d := range directProducts {
			if !d.Usable || !d.AutoOpenAllowed || !d.Enabled || d.Suspended || !d.ChannelOpen {
				continue
			}
			key := strings.ToUpper(strings.TrimSpace(d.ProductCode))
			p, ok := openable[key]
			if !ok {
				continue
			}
			if strings.TrimSpace(p.Issuer) == "" {
				p.Issuer = strings.TrimSpace(d.Issuer)
			}
			if strings.TrimSpace(p.BIN) == "" {
				p.BIN = strings.TrimSpace(d.BIN)
			}
			if _, exists := eligible[key]; !exists {
				eligible[key] = p
				eligibleOrder = append(eligibleOrder, p)
			}
		}
	}

	out := make([]ProductInfo, 0, len(eligibleOrder))
	seen := make(map[string]bool, len(eligibleOrder))
	appendCandidate := func(p ProductInfo) {
		key := strings.ToUpper(p.ProductCode)
		if !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}

	for _, rawCode := range preferredCodes {
		key := strings.ToUpper(strings.TrimSpace(rawCode))
		if key == "" {
			continue
		}
		if p, ok := eligible[key]; ok {
			appendCandidate(p)
		}
	}
	if strictPreferredOnly {
		return out, nil
	}

	if rules, err := c.GetCardRules(ctx, "gpt"); err == nil {
		for _, rule := range rules {
			for _, pref := range rule.SelectPriority {
				segType := strings.ToLower(strings.TrimSpace(pref.SegmentType))
				segKey := strings.TrimSpace(pref.SegmentKey)
				if segKey == "" {
					continue
				}
				if segType == "" || segType == "product" {
					if p, ok := eligible[strings.ToUpper(segKey)]; ok {
						appendCandidate(p)
					}
					continue
				}
				if segType == "bin" {
					prefIssuer := CanonicalCardIssuer(pref.Issuer)
					for _, p := range eligibleOrder {
						if strings.TrimSpace(p.BIN) != segKey {
							continue
						}
						if prefIssuer != "" {
							prodIssuer := CanonicalCardIssuer(p.Issuer)
							if prodIssuer != "" && prodIssuer != prefIssuer {
								continue
							}
							if prodIssuer == "" && !strings.EqualFold(strings.TrimSpace(p.Issuer), prefIssuer) {
								continue
							}
						}
						appendCandidate(p)
					}
				}
			}
		}
	}

	for _, p := range eligibleOrder {
		appendCandidate(p)
	}
	return out, nil
}
