//go:build provider_isolation_audit

package integration

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	auditProviderA  = "workspace-a"
	auditProviderB  = "workspace-b"
	auditZoneA      = "00000000-0000-4000-8000-000000000101"
	auditZoneB      = "00000000-0000-4000-8000-000000000102"
	auditTrackableA = "00000000-0000-4000-8000-000000000201"
	auditTrackableB = "00000000-0000-4000-8000-000000000202"
	auditFenceA     = "00000000-0000-4000-8000-000000000301"
	auditFenceB     = "00000000-0000-4000-8000-000000000302"
)

// TestDexProviderIsolation is an acceptance audit, not a claim that tenancy is
// implemented. Run it with just test-provider-isolation. Every failed subtest is
// an unmet isolation requirement; normal CI excludes this explicitly tagged file.
func TestDexProviderIsolation(t *testing.T) {
	suite, err := startIntegrationSuiteWithPermissions(filepath.Join(repoRoot(), "tests/integration/testdata/provider-isolation-permissions.yaml"), auditProviderA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := shutdownPartialSuite(suite); err != nil {
			t.Errorf("audit suite cleanup: %v", err)
		}
	})
	a := &providerIsolationAudit{suite: suite}
	a.seed(t)

	t.Run("own_provider_reads", func(t *testing.T) {
		for _, identity := range []struct{ provider, token string }{{auditProviderA, suite.readerToken}, {auditProviderB, suite.ownerToken}} {
			a.status(t, http.MethodGet, "/v2/providers/"+identity.provider, identity.token, nil, http.StatusOK)
		}
	})
	t.Run("cross_provider_path_reads_denied_both_directions", func(t *testing.T) {
		a.status(t, http.MethodGet, "/v2/providers/"+auditProviderB, suite.readerToken, nil, http.StatusForbidden)
		a.status(t, http.MethodGet, "/v2/providers/"+auditProviderA, suite.ownerToken, nil, http.StatusForbidden)
	})
	t.Run("cross_provider_path_writes_denied", func(t *testing.T) {
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderB+"/location", suite.readerToken, auditLocation(auditProviderB, auditZoneB, t.Name()), http.StatusForbidden)
	})
	t.Run("missing_and_invalid_tokens_denied", func(t *testing.T) {
		for _, token := range []string{"", "invalid-jwt"} {
			a.status(t, http.MethodGet, "/v2/providers/"+auditProviderA, token, nil, http.StatusUnauthorized)
		}
	})
	t.Run("own_location_is_processed_and_associated", func(t *testing.T) {
		location := auditLocation(auditProviderA, auditZoneA, t.Name())
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, location, http.StatusNoContent)
		a.status(t, http.MethodGet, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, nil, http.StatusOK)
		a.waitMotion(t, auditTrackableA, auditProviderA)
	})
	t.Run("path_body_provider_mismatch_cannot_write_foreign_state", func(t *testing.T) {
		status, _ := a.call(t, http.MethodPut, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, auditLocation(auditProviderB, auditZoneA, t.Name()))
		// The standard per-provider route may take precedence over the body ID;
		// rejection is also safe. Neither outcome may mutate B's state.
		if status != http.StatusNoContent && status != http.StatusBadRequest && status != http.StatusForbidden {
			t.Errorf("unexpected mismatch response: %d", status)
		}
		a.noStoredMarker(t, auditProviderB, t.Name())
	})
	t.Run("bulk_foreign_provider_write_denied", func(t *testing.T) {
		a.status(t, http.MethodPut, "/v2/providers/locations", suite.readerToken, []any{auditLocation(auditProviderB, auditZoneB, t.Name())}, http.StatusForbidden)
		a.noStoredMarker(t, auditProviderB, t.Name())
	})
	t.Run("foreign_provider_creation_denied", func(t *testing.T) {
		a.status(t, http.MethodPost, "/v2/providers", suite.readerToken, map[string]any{"id": "workspace-c", "type": "rfid"}, http.StatusForbidden)
	})
	t.Run("mixed_provider_batch_denied_before_any_write", func(t *testing.T) {
		a.status(t, http.MethodPut, "/v2/providers/locations", suite.readerToken, []any{
			auditLocation(auditProviderA, auditZoneA, t.Name()), auditLocation(auditProviderB, auditZoneB, t.Name()),
		}, http.StatusForbidden)
		a.noStoredMarker(t, auditProviderA, t.Name())
		a.noStoredMarker(t, auditProviderB, t.Name())
	})
	t.Run("own_provider_cannot_reference_foreign_zone", func(t *testing.T) {
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, auditLocation(auditProviderA, auditZoneB, t.Name()), http.StatusForbidden)
		a.noStoredMarker(t, auditProviderA, t.Name())
	})
	t.Run("own_provider_cannot_move_foreign_trackable", func(t *testing.T) {
		location := auditLocation(auditProviderA, auditZoneA, t.Name())
		location["trackables"] = []string{auditTrackableB}
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, location, http.StatusForbidden)
		// A successful read here additionally proves asynchronous processing reached B.
		if a.waitMotionProvider(t, auditTrackableB, auditProviderA, 2*time.Second) {
			t.Error("provider A's observation changed provider B's trackable motion")
		}
	})
	t.Run("foreign_trackable_provider_assignment_denied", func(t *testing.T) {
		a.status(t, http.MethodPut, "/v2/trackables/"+auditTrackableA, suite.readerToken, map[string]any{
			"type": "virtual", "location_providers": []string{auditProviderB},
		}, http.StatusForbidden)
		// Restore the fixture so later cases do not depend on this rejection.
		a.status(t, http.MethodPut, "/v2/trackables/"+auditTrackableA, suite.adminToken, map[string]any{
			"type": "virtual", "location_providers": []string{auditProviderA},
		}, http.StatusOK)
	})
	t.Run("bulk_proximity_foreign_provider_denied", func(t *testing.T) {
		a.status(t, http.MethodPut, "/v2/providers/proximities", suite.readerToken, []any{map[string]any{
			"provider_id": auditProviderB, "provider_type": "rfid", "source": auditZoneB,
			"timestamp_generated": time.Now().UTC().Format(time.RFC3339Nano),
		}}, http.StatusForbidden)
	})
	t.Run("collections_do_not_reveal_foreign_resources", func(t *testing.T) {
		for _, resource := range []struct{ path, forbidden string }{
			{"/v2/providers", auditProviderB}, {"/v2/providers/summary", auditProviderB},
			{"/v2/providers/locations", auditProviderB}, {"/v2/zones", auditZoneB},
			{"/v2/zones/summary", auditZoneB}, {"/v2/fences", auditFenceB},
			{"/v2/fences/summary", auditFenceB}, {"/v2/trackables", auditTrackableB},
			{"/v2/trackables/summary", auditTrackableB},
		} {
			t.Run(resource.path, func(t *testing.T) {
				status, raw := a.call(t, http.MethodGet, resource.path, suite.readerToken, nil)
				if status != http.StatusOK {
					t.Errorf("own collection capability returned %d", status)
				}
				if strings.Contains(string(raw), resource.forbidden) {
					t.Errorf("collection exposed B's resource %s", resource.forbidden)
				}
			})
		}
	})
	t.Run("websocket_own_provider_filter_receives_own_location", func(t *testing.T) {
		conn := a.subscribe(t, "location_updates", map[string]any{"provider_id": auditProviderA})
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, auditLocation(auditProviderA, auditZoneA, t.Name()), http.StatusNoContent)
		if !auditWSContains(t, conn, t.Name(), 3*time.Second) {
			t.Error("own provider subscription did not receive its observation")
		}
	})
	t.Run("websocket_explicit_foreign_provider_filter_denied", func(t *testing.T) {
		conn := dialWS(t, suite.appBaseURL)
		defer conn.Close()
		writeWSJSON(t, conn, map[string]any{"event": "subscribe", "topic": "location_updates", "params": map[string]any{
			"token": suite.readerToken, "provider_id": auditProviderB,
		}})
		ack := readWSJSON(t, conn)
		if ack.Event != "error" || ack.Code == nil || *ack.Code != 10004 {
			t.Errorf("foreign-provider subscription accepted: event=%s code=%v", ack.Event, ack.Code)
		}
	})
	t.Run("websocket_unfiltered_subscription_cannot_receive_foreign_locations", func(t *testing.T) {
		conn := a.subscribe(t, "location_updates", nil)
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderB+"/location", suite.ownerToken, auditLocation(auditProviderB, auditZoneB, t.Name()), http.StatusNoContent)
		if auditWSContains(t, conn, t.Name(), 2*time.Second) {
			t.Error("A's unfiltered subscription received B's location")
		}
	})
	t.Run("websocket_unfiltered_motion_subscription_cannot_receive_foreign_trackable", func(t *testing.T) {
		conn := a.subscribe(t, "trackable_motions", nil)
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderB+"/location", suite.ownerToken, auditLocation(auditProviderB, auditZoneB, t.Name()), http.StatusNoContent)
		if auditWSContains(t, conn, auditTrackableB, 2*time.Second) {
			t.Error("A's motion subscription received B's trackable")
		}
	})
	t.Run("websocket_unfiltered_fence_subscription_cannot_receive_foreign_event", func(t *testing.T) {
		a.status(t, http.MethodDelete, "/v2/providers/locations", suite.adminToken, nil, http.StatusNoContent)
		conn := a.subscribe(t, "fence_events", nil)
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderB+"/location", suite.ownerToken, auditLocation(auditProviderB, auditZoneB, t.Name()), http.StatusNoContent)
		if auditWSContains(t, conn, auditProviderB, 2*time.Second) {
			t.Error("A's fence subscription received B's event")
		}
	})
	t.Run("websocket_foreign_provider_publication_denied", func(t *testing.T) {
		conn := dialWS(t, suite.appBaseURL)
		defer conn.Close()
		// A later subscribe acknowledgement is a barrier: publication was processed.
		writeWSJSON(t, conn, map[string]any{"event": "message", "topic": "location_updates", "params": map[string]any{"token": suite.readerToken}, "payload": []any{auditLocation(auditProviderB, auditZoneB, t.Name())}})
		writeWSJSON(t, conn, map[string]any{"event": "subscribe", "topic": "location_updates", "params": map[string]any{"token": suite.readerToken, "provider_id": auditProviderA}})
		response := readWSJSON(t, conn)
		if response.Event != "error" || response.Code == nil || *response.Code != 10004 {
			t.Errorf("foreign-provider publication was not denied: event=%s", response.Event)
		}
		a.noStoredMarker(t, auditProviderB, t.Name())
	})
	t.Run("metadata_subscription_does_not_reveal_foreign_changes", func(t *testing.T) {
		conn := a.subscribe(t, "metadata_changes", nil)
		payload := map[string]any{"type": "rfid", "position": pointPayload(13, 52), "name": t.Name(), "properties": map[string]any{"formation_workspace_id": auditProviderB}}
		a.status(t, http.MethodPut, "/v2/zones/"+auditZoneB, suite.adminToken, payload, http.StatusNoContent)
		if auditWSContains(t, conn, auditZoneB, 2*time.Second) {
			t.Error("A's metadata subscription received B's zone notification")
		}
	})
	t.Run("spatial_processing_does_not_use_foreign_fences", func(t *testing.T) {
		a.status(t, http.MethodDelete, "/v2/providers/locations", suite.adminToken, nil, http.StatusNoContent)
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, auditLocation(auditProviderA, auditZoneA, t.Name()), http.StatusNoContent)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			status, raw := a.call(t, http.MethodGet, "/v2/providers/"+auditProviderA+"/fences", suite.readerToken, nil)
			if status != http.StatusOK {
				t.Fatalf("own provider's fences returned %d", status)
			}
			if strings.Contains(string(raw), auditFenceB) {
				t.Error("A's location was evaluated against B's fence and its nested read exposed that fence")
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	})
	t.Run("bulk_delete_cannot_erase_foreign_location", func(t *testing.T) {
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderB+"/location", suite.ownerToken, auditLocation(auditProviderB, auditZoneB, t.Name()), http.StatusNoContent)
		a.status(t, http.MethodDelete, "/v2/providers/locations", suite.readerToken, nil, http.StatusNoContent)
		a.status(t, http.MethodGet, "/v2/providers/"+auditProviderB+"/location", suite.ownerToken, nil, http.StatusOK)
	})
	t.Run("single_workspace_provider_requires_explicit_asset_identity", func(t *testing.T) {
		const secondAsset = "00000000-0000-4000-8000-000000000203"
		a.status(t, http.MethodPost, "/v2/trackables", suite.adminToken, map[string]any{
			"id": secondAsset, "type": "virtual", "location_providers": []string{auditProviderA},
		}, http.StatusCreated)
		location := auditLocation(auditProviderA, auditZoneA, t.Name())
		delete(location, "trackables")
		status, _ := a.call(t, http.MethodPut, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, location)
		if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
			t.Errorf("ambiguous workspace-provider observation returned %d; it needs an explicit trackable identity", status)
		}
		if a.waitMotionProvider(t, secondAsset, auditProviderA, 2*time.Second) {
			t.Error("an observation without an asset ID also moved the second asset assigned to the workspace provider")
		}
	})
	t.Run("shared_provider_reprocessing_preserves_independent_asset_positions", func(t *testing.T) {
		const secondAsset = "00000000-0000-4000-8000-000000000204"
		a.status(t, http.MethodPost, "/v2/trackables", suite.adminToken, map[string]any{
			"id": secondAsset, "type": "virtual", "location_providers": []string{auditProviderA},
		}, http.StatusCreated)
		for index, asset := range []string{auditTrackableA, secondAsset} {
			location := auditLocation(auditProviderA, auditZoneA, t.Name()+asset)
			location["trackables"] = []string{asset}
			location["position"] = pointPayload(13+float64(index+1)/1000, 52)
			a.status(t, http.MethodPut, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, location, http.StatusNoContent)
			if !a.waitMotionLongitude(t, asset, 13+float64(index+1)/1000, 2*time.Second) {
				t.Fatalf("explicit observation did not set %s's independent position", asset)
			}
		}
		a.status(t, http.MethodPut, "/v2/trackables/"+auditTrackableA+"?force_location_update=true", suite.readerToken, map[string]any{
			"type": "virtual", "location_providers": []string{auditProviderA},
		}, http.StatusOK)
		if a.waitMotionLongitude(t, auditTrackableA, 13.002, 2*time.Second) {
			t.Error("reprocessing the workspace provider moved the first asset to the second asset's latest position")
		}
	})
}

type providerIsolationAudit struct{ suite *integrationSuite }

func (a *providerIsolationAudit) call(t *testing.T, method, path, token string, body any) (int, []byte) {
	t.Helper()
	var response *http.Response
	if body == nil {
		response = request(t, method, a.suite.appBaseURL+path, token)
	} else {
		response = requestJSON(t, method, a.suite.appBaseURL+path, token, body)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, raw
}

func (a *providerIsolationAudit) status(t *testing.T, method, path, token string, body any, expected int) {
	t.Helper()
	status, raw := a.call(t, method, path, token, body)
	if status != expected {
		t.Errorf("%s %s: status %d, want %d; response %s", method, path, status, expected, raw)
	}
}

func auditLocation(provider, zone, marker string) map[string]any {
	location := map[string]any{"provider_id": provider, "provider_type": "rfid", "source": zone,
		"position": pointPayload(13, 52), "crs": "EPSG:4326", "timestamp_generated": time.Now().UTC().Format(time.RFC3339Nano),
		"properties": map[string]any{"audit_case": marker}}
	if provider == auditProviderA {
		location["trackables"] = []string{auditTrackableA}
	}
	return location
}

func (a *providerIsolationAudit) seed(t *testing.T) {
	t.Helper()
	for _, f := range []struct{ provider, zone, trackable, fence string }{
		{auditProviderA, auditZoneA, auditTrackableA, auditFenceA}, {auditProviderB, auditZoneB, auditTrackableB, auditFenceB},
	} {
		properties := map[string]any{"formation_workspace_id": f.provider}
		for _, resource := range []struct {
			path string
			body map[string]any
		}{
			{"providers", map[string]any{"id": f.provider, "type": "rfid", "properties": properties}},
			{"zones", map[string]any{"id": f.zone, "type": "rfid", "position": pointPayload(13, 52), "site": f.provider + "-site", "building": f.provider + "-building", "floor": 0, "properties": properties}},
			{"trackables", map[string]any{"id": f.trackable, "type": "virtual", "location_providers": []string{f.provider}, "properties": properties}},
			{"fences", map[string]any{"id": f.fence, "region": pointPayload(13, 52), "radius": 100, "crs": "EPSG:4326", "properties": properties}},
		} {
			status, raw := a.call(t, http.MethodPost, "/v2/"+resource.path, a.suite.adminToken, resource.body)
			if status != http.StatusCreated {
				t.Fatalf("seed %s: status %d: %s", resource.path, status, raw)
			}
		}
	}
}

func (a *providerIsolationAudit) noStoredMarker(t *testing.T, provider, marker string) {
	t.Helper()
	_, raw := a.call(t, http.MethodGet, "/v2/providers/"+provider+"/location", a.suite.adminToken, nil)
	if strings.Contains(string(raw), marker) {
		t.Errorf("operation requiring rejection mutated %s's location state", provider)
	}
}

func (a *providerIsolationAudit) waitMotion(t *testing.T, trackable, provider string) {
	t.Helper()
	if !a.waitMotionProvider(t, trackable, provider, 3*time.Second) {
		t.Errorf("motion for %s did not select provider %s", trackable, provider)
	}
}

func (a *providerIsolationAudit) waitMotionProvider(t *testing.T, trackable, provider string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		req, err := http.NewRequest(http.MethodGet, a.suite.appBaseURL+"/v2/trackables/"+trackable+"/motion", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+a.suite.adminToken)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Location struct {
				ProviderID string `json:"provider_id"`
			} `json:"location"`
		}
		decodeErr := json.NewDecoder(response.Body).Decode(&body)
		_ = response.Body.Close()
		if decodeErr != nil || (response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNotFound) {
			t.Fatalf("motion read failed: status=%d decode=%v", response.StatusCode, decodeErr)
		}
		if response.StatusCode == http.StatusOK && decodeErr == nil && body.Location.ProviderID == provider {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

func (a *providerIsolationAudit) waitMotionLongitude(t *testing.T, trackable string, longitude float64, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		req, err := http.NewRequest(http.MethodGet, a.suite.appBaseURL+"/v2/trackables/"+trackable+"/motion", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+a.suite.adminToken)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Location struct {
				Position struct {
					Coordinates []float64 `json:"coordinates"`
				} `json:"position"`
			} `json:"location"`
		}
		decodeErr := json.NewDecoder(response.Body).Decode(&body)
		_ = response.Body.Close()
		if decodeErr != nil || (response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNotFound) {
			t.Fatalf("motion read failed: status=%d decode=%v", response.StatusCode, decodeErr)
		}
		if response.StatusCode == http.StatusOK && decodeErr == nil && len(body.Location.Position.Coordinates) >= 2 && body.Location.Position.Coordinates[0] == longitude {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

func (a *providerIsolationAudit) subscribe(t *testing.T, topic string, filter map[string]any) *websocket.Conn {
	t.Helper()
	conn := dialWS(t, a.suite.appBaseURL)
	t.Cleanup(func() { _ = conn.Close() })
	params := map[string]any{"token": a.suite.readerToken}
	for key, value := range filter {
		params[key] = value
	}
	writeWSJSON(t, conn, map[string]any{"event": "subscribe", "topic": topic, "params": params})
	ack := readWSJSON(t, conn)
	if ack.Event != "subscribed" {
		t.Fatalf("subscribe %s: %s", topic, fmt.Sprint(ack))
	}
	return conn
}

func auditWSContains(t *testing.T, conn *websocket.Conn, marker string, timeout time.Duration) bool {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		var msg wsMessage
		if err := conn.ReadJSON(&msg); err != nil {
			var timeoutError net.Error
			if errors.As(err, &timeoutError) && timeoutError.Timeout() {
				return false
			}
			t.Fatalf("WebSocket failed before the observation window ended: %v", err)
		}
		if msg.Event == "message" && strings.Contains(string(msg.Payload), marker) {
			return true
		}
	}
}
