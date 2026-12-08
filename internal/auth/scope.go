package auth

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"strings"
	"unicode"
)

// Scope describes the trusted workspace or installation operator for a principal.
type Scope struct {
	workspaceID            string
	operator               bool
	geometryRevisionReader bool
}

// WorkspaceID is the bound FORMATION workspace, or empty for an operator.
func (s Scope) WorkspaceID() string { return s.workspaceID }

// ProviderID is the bound workspace's single Hub provider, or empty for an operator.
func (s Scope) ProviderID() string { return s.workspaceID }

// IsOperator reports whether this principal has an installation operator binding.
func (s Scope) IsOperator() bool { return s.operator }

// CanReadGeometryRevisions reports whether the trusted workspace binding grants commit readback.
func (s Scope) CanReadGeometryRevisions() bool {
	return s.workspaceID != "" && s.geometryRevisionReader
}

type scopeIdentity struct {
	issuer  string
	subject string
}

type scopeBinding struct {
	Issuer                 string `json:"issuer"`
	Subject                string `json:"subject"`
	WorkspaceID            string `json:"workspace_id"`
	Operator               bool   `json:"operator"`
	GeometryRevisionReader bool   `json:"geometry_revision_reader"`
}

type scopedAuthenticator struct {
	verifier Authenticator
	bindings map[scopeIdentity]Scope
}

func (a scopedAuthenticator) Authenticate(ctx context.Context, token string) (*Principal, error) {
	principal, err := a.verifier.Authenticate(ctx, token)
	if err != nil {
		return nil, err
	}
	issuer, _ := principal.Claims["iss"].(string)
	subject, _ := principal.Claims["sub"].(string)
	scope, ok := a.bindings[scopeIdentity{issuer: issuer, subject: subject}]
	if !ok {
		return nil, forbidden("token has no trusted scope binding")
	}
	bound := *principal
	bound.scope = scope
	return &bound, nil
}

func loadScopeBindings(path, issuer string) (map[scopeIdentity]Scope, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open AUTH_SCOPE_BINDINGS_FILE: %w", err)
	}
	defer file.Close()
	var rows []scopeBinding
	if err := json.UnmarshalRead(file, &rows, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("AUTH_SCOPE_BINDINGS_FILE must contain a single JSON array of scope bindings with exact, unique field names")
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("AUTH_SCOPE_BINDINGS_FILE must contain at least one binding")
	}
	bindings := make(map[scopeIdentity]Scope, len(rows))
	for i, row := range rows {
		if row.Issuer != issuer || !validBindingIdentifier(row.Issuer) || !validBindingIdentifier(row.Subject) {
			return nil, fmt.Errorf("scope binding %d requires AUTH_ISSUER and an exact nonempty subject", i+1)
		}
		if (row.Operator && row.WorkspaceID != "") || (!row.Operator && !validBindingIdentifier(row.WorkspaceID)) {
			return nil, fmt.Errorf("scope binding %d requires a workspace_id or operator: true", i+1)
		}
		if row.GeometryRevisionReader && row.Operator {
			return nil, fmt.Errorf("scope binding %d geometry_revision_reader requires a workspace_id", i+1)
		}
		identity := scopeIdentity{issuer: row.Issuer, subject: row.Subject}
		if _, ok := bindings[identity]; ok {
			return nil, fmt.Errorf("scope binding %d repeats an issuer and subject", i+1)
		}
		bindings[identity] = Scope{
			workspaceID: row.WorkspaceID, operator: row.Operator, geometryRevisionReader: row.GeometryRevisionReader,
		}
	}
	return bindings, nil
}

func validBindingIdentifier(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}
