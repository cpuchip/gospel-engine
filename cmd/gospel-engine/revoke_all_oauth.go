// Subcommand: revoke-all-oauth
//
// Usage (during restore from backup, BEFORE the engine is reachable again):
//
//	gospel-engine revoke-all-oauth
//
// Connects directly to GOSPEL_DB without running migrations, revokes every live
// MCP OAuth grant and token, and deletes every pending authorization code in
// one transaction. On a pre-008 backup where the OAuth tables do not exist yet,
// it prints a message and exits 0.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cpuchip/gospel-engine/internal/config"
)

func init() {
	if len(os.Args) >= 2 && os.Args[1] == "revoke-all-oauth" {
		if err := runRevokeAllOAuth(); err != nil {
			fmt.Fprintln(os.Stderr, "revoke-all-oauth failed:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func runRevokeAllOAuth() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := pgx.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("db connect: %w", err)
	}
	defer conn.Close(ctx)

	grants, tokens, codes, pre008, err := revokeAllOAuth(ctx, conn)
	if err != nil {
		return err
	}
	if pre008 {
		fmt.Println("OK: no mcp_oauth_grants table (pre-008 backup); nothing to revoke")
		return nil
	}
	fmt.Printf("OK: revoked %d live OAuth grants, %d live OAuth tokens, and deleted %d pending codes\n", grants, tokens, codes)
	return nil
}

// revokeAllOAuth ends every live MCP OAuth grant and token and removes pending
// codes in one transaction. When the OAuth tables do not exist yet (pre-008
// backup), it returns pre008=true and nil error without modifying the schema.
func revokeAllOAuth(ctx context.Context, conn *pgx.Conn) (grants, tokens, codes int64, pre008 bool, err error) {
	var reg *string
	if err = conn.QueryRow(ctx, `SELECT to_regclass('public.mcp_oauth_grants')`).Scan(&reg); err != nil {
		return 0, 0, 0, false, fmt.Errorf("check mcp_oauth_grants: %w", err)
	}
	if reg == nil {
		return 0, 0, 0, true, nil
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	gTag, err := tx.Exec(ctx, `UPDATE mcp_oauth_grants SET revoked_at = NOW() WHERE revoked_at IS NULL`)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("revoke grants: %w", err)
	}
	tTag, err := tx.Exec(ctx, `UPDATE mcp_oauth_tokens SET revoked_at = NOW() WHERE revoked_at IS NULL`)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("revoke tokens: %w", err)
	}
	cTag, err := tx.Exec(ctx, `DELETE FROM mcp_oauth_codes`)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("delete codes: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, 0, false, fmt.Errorf("commit tx: %w", err)
	}
	return gTag.RowsAffected(), tTag.RowsAffected(), cTag.RowsAffected(), false, nil
}
