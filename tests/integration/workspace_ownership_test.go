package integration

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/migrations"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
)

func TestWorkspaceOwnershipConstraintsAndOutbox(t *testing.T) {
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	network, err := tcnetwork.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := network.Remove(context.Background()); err != nil {
			t.Errorf("remove PostgreSQL fixture network: %v", err)
		}
	})
	pg, err := startSuitePostgres(ctx, network.Name)
	if pg != nil {
		testcontainers.CleanupContainer(t, pg)
	}
	if err != nil {
		t.Fatal(err)
	}
	host, err := pg.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := pg.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", "postgres://postgres:postgres@"+net.JoinHostPort(host, port.Port())+"/openrtls?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	gooseProvider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.Files)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gooseProvider.UpTo(ctx, 5); err != nil {
		t.Fatalf("migrate to the legacy schema: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO providers (id,type) VALUES ('legacy-provider','gps');
		INSERT INTO trackables (id,type,payload) VALUES (
		  '56aeca96-89ec-4cd7-87d1-f2e826163901','asset',
		  '{"location_providers":["legacy-provider","another-provider"],"properties":{"workspace_id":"workspace-a"}}');
		INSERT INTO fences (id,payload) VALUES (
		  '56aeca96-89ec-4cd7-87d1-f2e826163902','{"crs":"local","zone_id":"legacy-floor-alias"}');
		INSERT INTO zones (id,type) VALUES ('56aeca96-89ec-4cd7-87d1-f2e826163903','local');
	`); err != nil {
		t.Fatalf("seed legacy rows before upgrading: %v", err)
	}
	if _, err := gooseProvider.UpTo(ctx, 6); err != nil {
		t.Fatalf("migrate legacy rows to the ownership schema: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	exec := func(statement string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatalf("execute %q: %v", statement, err)
		}
	}
	reject := func(statement, code, constraint string) {
		t.Helper()
		_, err := conn.ExecContext(ctx, statement)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != code || pgErr.ConstraintName != constraint {
			t.Fatalf("execute %q: got %v, want SQLSTATE %s and constraint %q", statement, err, code, constraint)
		}
	}
	assert := func(query string) {
		t.Helper()
		var result bool
		if err := conn.QueryRowContext(ctx, query).Scan(&result); err != nil || !result {
			t.Fatalf("check %q: got %t (%v)", query, result, err)
		}
	}
	assert(`
		SELECT EXISTS (SELECT FROM trackables WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163901' AND workspace_id IS NULL)
		   AND EXISTS (SELECT FROM fences WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163902'
		                 AND workspace_id IS NULL AND zone_ref IS NULL AND payload ->> 'zone_id'='legacy-floor-alias')
		   AND NOT EXISTS (SELECT FROM hub_resource_ownership_claims)`)

	exec(`
		CREATE ROLE ownership_fixture_runtime NOLOGIN;
		GRANT USAGE ON SCHEMA public TO ownership_fixture_runtime;
		GRANT SELECT, INSERT, UPDATE, DELETE ON providers, trackables, zones, fences TO ownership_fixture_runtime;
		SET ROLE ownership_fixture_runtime;
	`)
	reject(`INSERT INTO hub_resource_ownership_claims VALUES ('trackable','bogus','workspace-a')`, "42501", "")
	assert(`
		SELECT NOT has_table_privilege(current_user, 'hub_resource_ownership_claims', 'UPDATE')
		   AND NOT has_table_privilege(current_user, 'hub_resource_ownership_claims', 'DELETE')`)
	reject(`INSERT INTO providers (id,type,workspace_id) VALUES ('wrong-id','gps','workspace-a')`,
		"23514", "providers_workspace_identity")
	exec(`INSERT INTO providers (id,type,workspace_id) VALUES ('workspace-a','gps','workspace-a'), ('workspace-b','gps','workspace-b')`)
	reject(`
		INSERT INTO trackables (id,type,payload,workspace_id) VALUES
		  ('56aeca96-89ec-4cd7-87d1-f2e826163904','asset',
		  '{"location_providers":["workspace-a","workspace-b"]}','workspace-a')`, "23514", "trackables_owned_provider")
	reject(`
		INSERT INTO zones (id,type,workspace_id) VALUES
		  ('56aeca96-89ec-4cd7-87d1-f2e826163904','local','legacy-provider')`, "23503", "zones_workspace_id_fkey")
	exec(`
		UPDATE zones SET workspace_id='workspace-a' WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163903';
		INSERT INTO zones (id,type,workspace_id,foreign_id) VALUES
		  ('56aeca96-89ec-4cd7-87d1-f2e826163904','local','workspace-b','formation:workspace-b:legacy');
		INSERT INTO trackables (id,type,payload,workspace_id) VALUES (
		  '56aeca96-89ec-4cd7-87d1-f2e826163904','asset','{"location_providers":["workspace-a"]}','workspace-a');
	`)
	reject(`INSERT INTO fences (id,payload,workspace_id) VALUES ('56aeca96-89ec-4cd7-87d1-f2e826163905','{"crs":"local"}','workspace-a')`,
		"23514", "fences_owned_local_zone")
	reject(`INSERT INTO fences (id,payload,workspace_id) VALUES (
		'56aeca96-89ec-4cd7-87d1-f2e826163905','{"crs":"local","zone_id":"56aeca96-89ec-4cd7-87d1-f2e826163904"}','workspace-a')`,
		"23503", "fences_owned_zone")
	exec(`INSERT INTO fences (id,payload,workspace_id) VALUES (
		'56aeca96-89ec-4cd7-87d1-f2e826163905','{"crs":"local","zone_id":"56aeca96-89ec-4cd7-87d1-f2e826163903"}','workspace-a')`)
	assert(`SELECT zone_ref='56aeca96-89ec-4cd7-87d1-f2e826163903' FROM fences WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163905'`)
	reject(`UPDATE trackables SET workspace_id='workspace-b', payload='{}' WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163904'`,
		"23514", "")
	exec(`DELETE FROM trackables WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163904'`)
	reject(`INSERT INTO trackables (id,type,workspace_id) VALUES ('56aeca96-89ec-4cd7-87d1-f2e826163904','asset','workspace-b')`,
		"23514", "")
	reject(`INSERT INTO trackables (id,type) VALUES ('56aeca96-89ec-4cd7-87d1-f2e826163904','asset')`, "23514", "")
	exec(`RESET ROLE`)

	assert(`
		SELECT EXISTS (
		  SELECT FROM hub_resource_ownership_claims
		  WHERE resource_kind='trackable' AND resource_id='56aeca96-89ec-4cd7-87d1-f2e826163904' AND workspace_id='workspace-a'
		) AND EXISTS (
		  SELECT FROM hub_config_changes
		  WHERE resource_kind='zone' AND operation='UPDATE'
		    AND current ->> 'id'='56aeca96-89ec-4cd7-87d1-f2e826163903'
		    AND previous ? 'workspace_id' AND previous ->> 'workspace_id' IS NULL
		    AND current ->> 'workspace_id'='workspace-a'
		) AND EXISTS (
		  SELECT FROM hub_config_changes
		  WHERE resource_kind='trackable' AND operation='DELETE'
		    AND previous ->> 'id'='56aeca96-89ec-4cd7-87d1-f2e826163904'
		    AND previous ->> 'workspace_id'='workspace-a' AND current IS NULL
		)`)

	if _, err := gooseProvider.UpTo(ctx, 8); err != nil {
		t.Fatalf("migrate to geometry commit receipts: %v", err)
	}
	const workspaceReceipts = "public.hub_geometry_commit_receipts WHERE workspace_id='workspace-a'"
	assert("SELECT count(*)=2 AND count(geometry_revision)=0 FROM " + workspaceReceipts)
	exec(`
		GRANT SELECT ON public.hub_geometry_commit_receipts TO ownership_fixture_runtime;
		SET ROLE ownership_fixture_runtime;
		BEGIN;
		UPDATE zones SET payload='{"radius":1.0}' WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163903';
		UPDATE fences SET payload=payload || '{"name":"dispatch"}' WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163905';
		COMMIT;
	`)
	assert("SELECT count(*)=2 AND count(DISTINCT geometry_revision)=1 AND bool_and(NOT geometry_deleted) FROM " + workspaceReceipts)
	exec("RESET ROLE")
	assert(`
		SELECT EXISTS (
		  SELECT FROM public.hub_geometry_commit_receipts AS receipt
		  JOIN public.hub_config_changes AS event ON event.revision=receipt.geometry_revision
		    AND event.resource_kind=receipt.resource_kind AND event.current->>'id'=receipt.resource_id
		  WHERE receipt.resource_kind='zone' AND receipt.workspace_id='workspace-a'
		    AND receipt.geometry_payload_sha256 =
		        encode(sha256(convert_to('{"radius": 1.0}', 'UTF8')), 'hex')
		)`)
	exec(`
		BEGIN;
		UPDATE zones SET payload='{"radius":2}' WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163903';
		ROLLBACK;
	`)
	assert("SELECT count(DISTINCT geometry_revision)=1 FROM " + workspaceReceipts)
	exec(`
		DELETE FROM public.hub_config_outbox WHERE revision IN (
		  SELECT geometry_revision FROM public.hub_geometry_commit_receipts WHERE workspace_id='workspace-a');
	`)
	assert("SELECT count(*)=2 AND count(DISTINCT geometry_revision)=1 AND count(geometry_payload_sha256)=2 FROM " + workspaceReceipts)
	exec("SET ROLE ownership_fixture_runtime")
	exec(`UPDATE zones SET payload='{"radius":1.00}' WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163903'`)
	assert("SELECT count(DISTINCT geometry_revision)=2 FROM " + workspaceReceipts)
	exec(`DELETE FROM fences WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163905'`)
	assert("SELECT count(*)=2 AND count(DISTINCT geometry_revision)=2 AND count(geometry_payload_sha256)=1 FROM " + workspaceReceipts)
	assert("SELECT geometry_deleted AND geometry_payload_sha256 IS NULL FROM " + workspaceReceipts + " AND resource_kind='fence'")

	exec("RESET ROLE")
	if _, err := gooseProvider.UpTo(ctx, 9); err != nil {
		t.Fatalf("migrate to source-aware geometry receipts: %v", err)
	}
	assert(`SELECT NOT EXISTS (
		SELECT FROM public.hub_geometry_tombstone_sources WHERE workspace_id='workspace-a'
	)`)
	exec(`
		GRANT SELECT ON public.hub_geometry_tombstone_sources TO ownership_fixture_runtime;
		SET ROLE ownership_fixture_runtime;
	`)
	const unchanged = `UPDATE zones SET updated_at=now() WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163904'
		AND workspace_id='workspace-b' AND foreign_id='formation:workspace-b:legacy'`
	const older = "FROM public.hub_geometry_commit_receipts WHERE workspace_id='workspace-b' AND resource_kind='zone'"
	exec(unchanged)
	assert("SELECT geometry_revision IS NULL " + older)
	bootstrap := "BEGIN; SELECT set_config('open_location_hub.geometry_receipt_bootstrap', 'true', true); " + unchanged + "; COMMIT"
	exec(bootstrap)
	assert("SELECT geometry_revision > 0 AND NOT geometry_deleted " + older)
	exec(bootstrap)
	exec("RESET ROLE")
	assert(`
		SELECT count(*)=1 FROM public.hub_config_changes
		WHERE resource_kind='zone' AND operation='UPDATE'
		  AND current->>'id'='56aeca96-89ec-4cd7-87d1-f2e826163904'
		  AND current-'updated_at'=previous-'updated_at'
	`)
	exec(`
		SET ROLE ownership_fixture_runtime;
		DELETE FROM zones WHERE id='56aeca96-89ec-4cd7-87d1-f2e826163904'
		  AND workspace_id='workspace-b' AND foreign_id='formation:workspace-b:legacy';
		RESET ROLE;
		DELETE FROM public.hub_config_outbox WHERE revision IN (
		  SELECT geometry_revision FROM public.hub_geometry_commit_receipts WHERE workspace_id='workspace-b');
	`)
	assert(`
		SELECT geometry_tombstone_foreign_id='formation:workspace-b:legacy'
		FROM public.hub_geometry_tombstone_sources WHERE workspace_id='workspace-b' AND resource_kind='zone'
	`)
}
