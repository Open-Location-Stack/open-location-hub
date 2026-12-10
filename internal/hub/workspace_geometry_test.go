package hub

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestWorkspaceGeometryUsesTrustedOwner(t *testing.T) {
	t.Parallel()
	ctx, operator := geometryTestPrincipals(t)
	own := uuid.New()
	foreign := uuid.New()
	zoneBody := json.RawMessage(`{"type":"uwb","incomplete_configuration":true,"workspace_id":"workspace-b"}`)
	queries := &workspaceGeometryTestQueries{t: t, own: own, legacy: uuid.New()}
	s := &Service{queries: queries, now: time.Now, metadata: &MetadataCache{
		snapshot: newMetadataSnapshot([]zoneRecord{{Zone: gen.Zone{Id: foreign}}}, nil, nil, nil),
	}}
	if _, err := s.CreateZone(ctx, zoneBody); err != nil {
		t.Fatalf("create zone: %v", err)
	}
	if zones, err := s.ListZones(ctx); err != nil || len(zones) != 0 {
		t.Fatalf("zone list included the global cache: %+v, %v", zones, err)
	}
	if zones, err := s.ListZones(t.Context()); err != nil || len(zones) != 2 {
		t.Fatalf("legacy zone list did not see both cached zones: %+v, %v", zones, err)
	}
	_, err := s.GetZone(ctx, foreign)
	requireGeometryStatus(t, err, http.StatusNotFound)
	_, err = s.GetZoneCreateFence(ctx, foreign)
	requireGeometryStatus(t, err, http.StatusNotFound)
	_, err = s.PutZoneTransform(ctx, foreign, json.RawMessage(`{"position":{"type":"Point","coordinates":[0,0]}}`))
	requireGeometryStatus(t, err, http.StatusNotFound)
	_, err = s.UpdateZone(ctx, foreign, zoneBody)
	requireGeometryStatus(t, err, http.StatusNotFound)
	requireGeometryStatus(t, s.DeleteZone(ctx, foreign), http.StatusNotFound)

	fenceBody := func(ref string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"crs":"local","region":{"type":"Point","coordinates":[0,0]},"zone_id":%q,"workspace_id":"workspace-b","custom":"retain"}`, ref))
	}
	_, err = s.CreateFence(ctx, json.RawMessage(`{"crs":" local ","region":{"type":"Point","coordinates":[0,0]}}`))
	requireGeometryStatus(t, err, http.StatusBadRequest)
	created, err := s.CreateFence(ctx, fenceBody("floor-a"))
	if err != nil || created.ZoneId == nil || *created.ZoneId != own.String() {
		t.Fatalf("create fence should canonicalize its zone: %+v, %v", created, err)
	}
	if fences, err := s.ListFences(ctx); err != nil || len(fences) != 0 {
		t.Fatalf("fence list included the global cache: %+v, %v", fences, err)
	}
	_, err = s.CreateFence(ctx, fenceBody(foreign.String()))
	requireGeometryStatus(t, err, http.StatusNotFound)
	if _, err := s.UpdateFence(ctx, own, fenceBody(own.String())); err != nil {
		t.Fatalf("update fence with owned zone: %v", err)
	}
	_, err = s.UpdateFence(ctx, own, fenceBody(foreign.String()))
	requireGeometryStatus(t, err, http.StatusNotFound)
	_, err = s.UpdateFence(ctx, foreign, fenceBody("floor-a"))
	requireGeometryStatus(t, err, http.StatusNotFound)
	_, err = s.GetFence(ctx, foreign)
	requireGeometryStatus(t, err, http.StatusNotFound)
	requireGeometryStatus(t, s.DeleteFence(ctx, foreign), http.StatusNotFound)

	updated, err := s.UpdateFence(operator, own, fenceBody("floor-a"))
	if err != nil || updated.ZoneId == nil || *updated.ZoneId != own.String() {
		t.Fatalf("operator did not use the owned fence's workspace: %+v, %v", updated, err)
	}
	_, err = s.UpdateFence(operator, own, fenceBody(foreign.String()))
	requireGeometryStatus(t, err, http.StatusNotFound)
	updated, err = s.UpdateFence(operator, queries.legacy, fenceBody("legacy-floor"))
	if err != nil || updated.ZoneId == nil || *updated.ZoneId != "legacy-floor" {
		t.Fatalf("operator's unowned fence lost its legacy zone reference: %+v, %v", updated, err)
	}
}

type workspaceGeometryTestQueries struct {
	sqlcgen.Querier
	t      *testing.T
	own    uuid.UUID
	legacy uuid.UUID
}

func (q *workspaceGeometryTestQueries) requireWorkspace(workspace pgtype.Text) {
	q.t.Helper()
	if !workspace.Valid || workspace.String != "workspace-a" {
		q.t.Fatalf("unexpected workspace predicate: %+v", workspace)
	}
}

func (q *workspaceGeometryTestQueries) CreateZone(_ context.Context, args sqlcgen.CreateZoneParams) (sqlcgen.Zone, error) {
	q.requireWorkspace(args.WorkspaceID)
	return sqlcgen.Zone{Payload: args.Payload}, nil
}

func (q *workspaceGeometryTestQueries) ListWorkspaceZones(_ context.Context, workspace pgtype.Text) ([]sqlcgen.Zone, error) {
	q.requireWorkspace(workspace)
	return nil, nil
}

func (q *workspaceGeometryTestQueries) GetWorkspaceZone(_ context.Context, args sqlcgen.GetWorkspaceZoneParams) (sqlcgen.Zone, error) {
	q.requireWorkspace(args.WorkspaceID)
	return sqlcgen.Zone{}, pgx.ErrNoRows
}

func (q *workspaceGeometryTestQueries) UpdateWorkspaceZone(_ context.Context, args sqlcgen.UpdateWorkspaceZoneParams) (sqlcgen.Zone, error) {
	q.requireWorkspace(args.WorkspaceID)
	return sqlcgen.Zone{}, pgx.ErrNoRows
}

func (q *workspaceGeometryTestQueries) DeleteWorkspaceZone(_ context.Context, args sqlcgen.DeleteWorkspaceZoneParams) (pgtype.Text, error) {
	q.requireWorkspace(args.WorkspaceID)
	return pgtype.Text{}, pgx.ErrNoRows
}

func (q *workspaceGeometryTestQueries) ResolveWorkspaceZoneID(_ context.Context, args sqlcgen.ResolveWorkspaceZoneIDParams) (pgtype.UUID, error) {
	q.requireWorkspace(args.WorkspaceID)
	if args.ZoneID == uuidParam(q.own) || (!args.ZoneID.Valid && args.Reference.String == "floor-a") {
		return uuidParam(q.own), nil
	}
	return pgtype.UUID{}, pgx.ErrNoRows
}

func (q *workspaceGeometryTestQueries) CreateFence(_ context.Context, args sqlcgen.CreateFenceParams) (sqlcgen.Fence, error) {
	q.requireWorkspace(args.WorkspaceID)
	q.requireCanonicalFence(args.Payload)
	return sqlcgen.Fence{Payload: args.Payload}, nil
}

func (q *workspaceGeometryTestQueries) GetFenceWorkspace(_ context.Context, id pgtype.UUID) (pgtype.Text, error) {
	switch id {
	case uuidParam(q.own):
		return pgtype.Text{String: "workspace-a", Valid: true}, nil
	case uuidParam(q.legacy):
		return pgtype.Text{}, nil
	default:
		return pgtype.Text{}, pgx.ErrNoRows
	}
}

func (q *workspaceGeometryTestQueries) UpdateFenceWithOwner(_ context.Context, args sqlcgen.UpdateFenceWithOwnerParams) (sqlcgen.Fence, error) {
	if args.ID == uuidParam(q.legacy) && !args.WorkspaceID.Valid {
		return sqlcgen.Fence{Payload: args.Payload}, nil
	}
	q.requireWorkspace(args.WorkspaceID)
	q.requireCanonicalFence(args.Payload)
	if args.ID != uuidParam(q.own) {
		return sqlcgen.Fence{}, pgx.ErrNoRows
	}
	return sqlcgen.Fence{Payload: args.Payload}, nil
}

func (q *workspaceGeometryTestQueries) GetWorkspaceFence(_ context.Context, args sqlcgen.GetWorkspaceFenceParams) (sqlcgen.Fence, error) {
	q.requireWorkspace(args.WorkspaceID)
	return sqlcgen.Fence{}, pgx.ErrNoRows
}

func (q *workspaceGeometryTestQueries) ListWorkspaceFences(_ context.Context, workspace pgtype.Text) ([]sqlcgen.Fence, error) {
	q.requireWorkspace(workspace)
	return nil, nil
}

func (q *workspaceGeometryTestQueries) DeleteWorkspaceFence(_ context.Context, args sqlcgen.DeleteWorkspaceFenceParams) (pgtype.Text, error) {
	q.requireWorkspace(args.WorkspaceID)
	return pgtype.Text{}, pgx.ErrNoRows
}

func (q *workspaceGeometryTestQueries) requireCanonicalFence(payload []byte) {
	q.t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(payload, &doc); err != nil || doc["zone_id"] != q.own.String() || doc["custom"] != "retain" {
		q.t.Fatalf("expected a canonical zone UUID and preserved payload: %v, %v", doc, err)
	}
}

func requireGeometryStatus(t *testing.T, err error, status int) {
	t.Helper()
	var failure *HTTPError
	if !errors.As(err, &failure) || failure.Status != status {
		t.Fatalf("expected status %d, got %v", status, err)
	}
}

func geometryTestPrincipals(t *testing.T) (context.Context, context.Context) {
	t.Helper()
	const issuer = "workspace-issuer"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pub := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	path := filepath.Join(t.TempDir(), "bindings.json")
	if err := os.WriteFile(path, []byte(`[
		{"issuer":"workspace-issuer","subject":"agent-a","workspace_id":"workspace-a","geometry_revision_reader":true},
		{"issuer":"workspace-issuer","subject":"hub-operator","operator":true}
	]`), 0o600); err != nil {
		t.Fatal(err)
	}
	verifier, err := auth.NewAuthenticator(t.Context(), config.AuthConfig{Enabled: true, Mode: "static", Issuer: issuer,
		Audience: []string{"hub"}, AllowedAlgs: []string{"RS256"}, StaticPublicKeys: []string{string(pub)},
		ScopeBindingsFile: path, PermissionsFile: "unused.yaml", RolesClaim: "groups", OwnedResourcesClaim: "owned_resources"})
	if err != nil {
		t.Fatal(err)
	}
	principalFor := func(subject string) context.Context {
		t.Helper()
		token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": issuer, "sub": subject, "aud": "hub", "exp": time.Now().Add(time.Hour).Unix(), "workspace_id": "workspace-b",
		}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		principal, err := verifier.Authenticate(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
		return auth.WithPrincipal(t.Context(), principal)
	}
	return principalFor("agent-a"), principalFor("hub-operator")
}
