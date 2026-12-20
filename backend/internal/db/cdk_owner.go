package db

import (
	"context"
	"database/sql"
	"errors"
)

type CDKOwnerSession struct {
	Product, Plan, PreflightDigest      string
	CodeDigest, VerifiedPreflightDigest string
	CardID                              int64
}

func SaveCDKOwnerPreview(ctx context.Context, token, device, product, plan string, expires, now int64) error {
	return SaveCDKOwnerPreviewWithCode(ctx, token, device, "", product, plan, expires, now)
}

func SaveCDKOwnerPreviewWithCode(ctx context.Context, token, device, codeDigest, product, plan string, expires, now int64) error {
	tx, err := DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM cdk_owner_redeem_sessions WHERE expires_at<=?", now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO cdk_owner_redeem_sessions
		(token_digest,device_digest,code_digest,product,plan,expires_at) VALUES(?,?,?,?,?,?)`,
		token, device, codeDigest, product, plan, expires); err != nil {
		return err
	}
	return tx.Commit()
}

func SaveCDKOwnerVerifiedPreflight(ctx context.Context, token, device, preflightDigest string, now int64) error {
	if token == "" || device == "" || preflightDigest == "" {
		return nil
	}
	_, err := DB.ExecContext(ctx, `UPDATE cdk_owner_redeem_sessions
		SET verified_preflight_digest=?
		WHERE token_digest=? AND device_digest=? AND expires_at>?`,
		preflightDigest, token, device, now)
	return err
}

func LookupCDKOwnerCodeCard(ctx context.Context, codeDigest string) (int64, error) {
	if codeDigest == "" {
		return 0, nil
	}
	var cardID int64
	err := DB.QueryRowContext(ctx, `SELECT card_id FROM cdk_owner_code_cards WHERE code_digest=?`, codeDigest).Scan(&cardID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return cardID, err
}

func RecordCDKOwnerCodeCard(ctx context.Context, codeDigest, plan string, cardID, now int64) error {
	if codeDigest == "" || cardID <= 0 {
		return nil
	}
	_, err := DB.ExecContext(ctx, `INSERT OR IGNORE INTO cdk_owner_code_cards(code_digest,plan,card_id,created_at)
		VALUES(?,?,?,?)`, codeDigest, plan, cardID, now)
	return err
}

func LoadCDKOwnerSession(ctx context.Context, token, device string, now int64) (CDKOwnerSession, error) {
	var session CDKOwnerSession
	err := DB.QueryRowContext(ctx, `SELECT product,plan,preflight_digest,card_id,code_digest,verified_preflight_digest
		FROM cdk_owner_redeem_sessions
		WHERE token_digest=? AND device_digest=? AND expires_at>?`, token, device, now).
		Scan(&session.Product, &session.Plan, &session.PreflightDigest, &session.CardID, &session.CodeDigest, &session.VerifiedPreflightDigest)
	return session, err
}

func LockCDKOwnerCard(ctx context.Context, token, device, preflight string, card int64, now int64) (CDKOwnerSession, error) {
	if _, err := DB.ExecContext(ctx, `UPDATE cdk_owner_redeem_sessions SET card_id=?,preflight_digest=?
		WHERE token_digest=? AND device_digest=? AND expires_at>? AND card_id=0 AND product='gpt'`,
		card, preflight, token, device, now); err != nil {
		return CDKOwnerSession{}, err
	}
	return LoadCDKOwnerSession(ctx, token, device, now)
}
