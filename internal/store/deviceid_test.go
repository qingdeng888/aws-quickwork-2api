package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"regexp"
	"testing"
)

var deviceUUIDRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestDeviceIDGeneratedOnceAndPreserved(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "quickwork.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	a := &Account{Email: "user@example.com", TenantURL: "https://tenant.example", Provider: "social", AccessToken: "one"}
	if err := st.Save(ctx, a); err != nil {
		t.Fatal(err)
	}
	if !deviceUUIDRE.MatchString(a.DeviceID) {
		t.Fatalf("device id = %q, want v4 UUID", a.DeviceID)
	}
	first := a.DeviceID

	// Re-login supplies a new account value without a device id; the store
	// must keep the existing fingerprint.
	b := &Account{Email: "user@example.com", TenantURL: "https://tenant.example", Provider: "social", AccessToken: "two"}
	if err := st.Save(ctx, b); err != nil {
		t.Fatal(err)
	}
	if b.DeviceID != first {
		t.Fatalf("relogin device id = %q, want %q", b.DeviceID, first)
	}
	got, err := st.Get(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DeviceID != first || got.AccessToken != "two" {
		t.Fatalf("stored = %#v", got)
	}

	// Token refresh uses Update; it must keep the same device id too.
	got.AccessToken = "three"
	if err := st.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	got2, err := st.Get(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.DeviceID != first || got2.AccessToken != "three" {
		t.Fatalf("after update = %#v", got2)
	}
}

func TestDeviceIDMigrationFromOldSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
CREATE TABLE accounts (
	id             INTEGER PRIMARY KEY AUTOINCREMENT,
	email          TEXT NOT NULL DEFAULT '' COLLATE NOCASE,
	display_name   TEXT NOT NULL DEFAULT '',
	provider       TEXT NOT NULL DEFAULT '',
	build_stage    TEXT NOT NULL DEFAULT 'prod',
	region         TEXT NOT NULL DEFAULT '',
	tenant_url     TEXT NOT NULL DEFAULT '',
	ws_host        TEXT NOT NULL DEFAULT '',
	ws_path        TEXT NOT NULL DEFAULT '',
	access_token   TEXT NOT NULL DEFAULT '',
	refresh_token  TEXT NOT NULL DEFAULT '',
	id_token       TEXT NOT NULL DEFAULT '',
	actor_arn      TEXT NOT NULL DEFAULT '',
	aws_account_id TEXT NOT NULL DEFAULT '',
	account_name   TEXT NOT NULL DEFAULT '',
	client_id      TEXT NOT NULL DEFAULT '',
	client_secret  TEXT NOT NULL DEFAULT '',
	issuer_url     TEXT NOT NULL DEFAULT '',
	idc_region     TEXT NOT NULL DEFAULT '',
	auth_endpoint  TEXT NOT NULL DEFAULT '',
	token_endpoint TEXT NOT NULL DEFAULT '',
	redirect_uri   TEXT NOT NULL DEFAULT '',
	user_info      TEXT NOT NULL DEFAULT '',
	expires_at     INTEGER NOT NULL DEFAULT 0,
	obtained_at    INTEGER NOT NULL DEFAULT 0,
	created_at     INTEGER NOT NULL DEFAULT 0,
	updated_at     INTEGER NOT NULL DEFAULT 0,
	last_used_at   INTEGER NOT NULL DEFAULT 0,
	use_count      INTEGER NOT NULL DEFAULT 0,
	disabled       INTEGER NOT NULL DEFAULT 0,
	last_error     TEXT NOT NULL DEFAULT ''
);
INSERT INTO accounts (email, provider, tenant_url, ws_host, access_token) VALUES ('old@example.com', 'social', 'https://tenant.example', 'q.example', 'tok');
`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	list, err := st.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || !deviceUUIDRE.MatchString(list[0].DeviceID) {
		t.Fatalf("migrated accounts = %#v", list)
	}
}
