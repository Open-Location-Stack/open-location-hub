//go:build provider_isolation_audit

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/mqtt"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/formation-res/open-location-hub/internal/transform"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/testcontainers/testcontainers-go"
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
	suite, err := startIntegrationSuiteWithPermissions(
		filepath.Join(repoRoot(), "tests/integration/testdata/provider-isolation-permissions.yaml"), auditProviderA+","+auditProviderB, prepareProviderIsolationFixture,
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := shutdownPartialSuite(suite); err != nil {
			t.Errorf("audit suite cleanup: %v", err)
		}
	})
	a := &providerIsolationAudit{suite: suite}

	t.Run("own_provider_reads", func(t *testing.T) {
		for _, identity := range []struct{ provider, token string }{{auditProviderA, suite.readerToken}, {auditProviderB, suite.ownerToken}} {
			a.status(t, http.MethodGet, "/v2/providers/"+identity.provider, identity.token, nil, http.StatusOK)
		}
	})
	t.Run("cross_provider_path_reads_denied_both_directions", func(t *testing.T) {
		for _, target := range []struct{ provider, token string }{{auditProviderB, suite.readerToken}, {auditProviderA, suite.ownerToken}} {
			status, body := a.call(t, http.MethodGet, "/v2/providers/"+target.provider, target.token, nil)
			if status != http.StatusForbidden && status != http.StatusNotFound {
				t.Errorf("foreign provider read returned %d: %s", status, body)
			}
		}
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
	t.Run("mqtt_scoped_topics_enforce_publication_identity", func(t *testing.T) {
		// The disposable broker is open. This checks Hub admission on the
		// configured topic; production relies on broker-authenticated write ACLs.
		publisher := mqttPublisher(t, suite.brokerURL)
		defer publisher.Disconnect(250)
		publish := func(provider string, payload any) {
			t.Helper()
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			if err := publishMQTT(publisher, mqtt.TopicLocationPub(provider), raw); err != nil {
				t.Fatal(err)
			}
		}
		location := func(provider string) string {
			_, raw := a.call(t, http.MethodGet, "/v2/providers/"+provider+"/location", suite.adminToken, nil)
			return string(raw)
		}
		const accepted = "mqtt-authorized-location"
		publish(auditProviderA, auditLocation(auditProviderA, auditZoneA, accepted))
		deadline := time.Now().Add(3 * time.Second)
		for {
			if strings.Contains(location(auditProviderA), accepted) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("operator never saw the authorized MQTT observation")
			}
			time.Sleep(25 * time.Millisecond)
		}
		const rejectedPrefix = "mqtt-rejected-"
		publish(auditProviderA, []any{
			auditLocation(auditProviderA, auditZoneA, rejectedPrefix+"valid-prefix"),
			auditLocation(auditProviderB, auditZoneB, rejectedPrefix+"foreign-item"),
		})
		publish(auditProviderB, auditLocation(auditProviderB, auditZoneB, rejectedPrefix+"unregistered-topic"))
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
			if strings.Contains(location(auditProviderA), rejectedPrefix) || strings.Contains(location(auditProviderB), rejectedPrefix) {
				t.Fatal("operator saw an observation from a rejected MQTT publication")
			}
		}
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
		// A foreign location must exist for its absence from A's collection to prove scope.
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderB+"/location", suite.ownerToken, auditLocation(auditProviderB, auditZoneB, t.Name()), http.StatusNoContent)
		a.status(t, http.MethodGet, "/v2/providers/"+auditProviderB+"/location", suite.adminToken, nil, http.StatusOK)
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
	t.Run("metadata_delete_subscription_only_receives_its_workspace", func(t *testing.T) {
		createZone := func(token, name string) string {
			t.Helper()
			status, body := a.call(t, http.MethodPost, "/v2/zones", token,
				map[string]any{"type": "rfid", "position": pointPayload(13, 52), "name": name})
			var zone struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(body, &zone); err != nil || status != http.StatusCreated || zone.ID == "" {
				t.Fatalf("create disposable zone %s: status=%d body=%s error=%v", name, status, body, err)
			}
			return zone.ID
		}
		own := createZone(suite.readerToken, "delete-notification-a")
		foreign := createZone(suite.ownerToken, "delete-notification-b")
		conn := a.subscribe(t, "metadata_changes", map[string]any{"type": "zone", "operation": "delete"})
		a.status(t, http.MethodDelete, "/v2/zones/"+foreign, suite.adminToken, nil, http.StatusNoContent)
		a.status(t, http.MethodDelete, "/v2/zones/"+own, suite.adminToken, nil, http.StatusNoContent)
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		seenOwn := false
		for {
			var msg wsMessage
			if err := conn.ReadJSON(&msg); err != nil {
				var timeout net.Error
				if errors.As(err, &timeout) && timeout.Timeout() {
					break
				}
				t.Fatalf("read metadata delete: %v", err)
			}
			var changes []struct {
				ID        string `json:"id"`
				Operation string `json:"operation"`
			}
			if msg.Event != "message" || msg.Topic != "metadata_changes" {
				continue
			}
			if err := json.Unmarshal(msg.Payload, &changes); err != nil {
				t.Fatal(err)
			}
			for _, change := range changes {
				if change.ID == foreign {
					t.Fatal("foreign workspace deletion was delivered")
				}
				seenOwn = seenOwn || change.ID == own && change.Operation == "delete"
			}
		}
		if !seenOwn {
			t.Fatal("same-workspace operator deletion was not delivered")
		}
	})
	t.Run("workspace_rpc_cannot_discover_or_dispatch_to_broker_handlers", func(t *testing.T) {
		const method = "com.omlox.ping"
		const device = "audit-external-handler"
		broadcast := mqtt.TopicRPCRequest(method)
		targeted := mqtt.TopicRPCRequestHandler(method, device)
		subscriber, messages := mqttSubscriber(t, suite.brokerURL, broadcast, targeted)
		defer subscriber.Disconnect(250)
		publisher := mqttPublisher(t, suite.brokerURL)
		defer publisher.Disconnect(250)
		announcement := []byte(`{"id":"audit-external-handler","method_name":"com.omlox.ping"}`)
		published := publisher.Publish(mqtt.TopicRPCAvailable(method), 1, true, announcement)
		if !published.WaitTimeout(3 * time.Second) {
			t.Fatal("external handler announcement timed out")
		}
		if err := published.Error(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(3 * time.Second); ; {
			status, body := a.call(t, http.MethodGet, "/v2/rpc/available", suite.adminToken, nil)
			if status == http.StatusOK && bytes.Contains(body, []byte(device)) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("operator did not see the broker handler: %d %s", status, body)
			}
			time.Sleep(25 * time.Millisecond)
		}
		status, body := a.call(t, http.MethodGet, "/v2/rpc/available", suite.readerToken, nil)
		if status != http.StatusOK || !bytes.Contains(body, []byte(method)) || bytes.Contains(body, []byte(device)) || bytes.Contains(body, []byte("com.omlox.core.xcmd")) {
			t.Fatalf("workspace RPC discovery was not limited to local diagnostics: %d %s", status, body)
		}
		status, body = a.call(t, http.MethodPut, "/v2/rpc", suite.readerToken, map[string]any{"jsonrpc": "2.0", "id": "local", "method": method})
		if status != http.StatusOK || !bytes.Contains(body, []byte(`"pong"`)) {
			t.Fatalf("workspace local ping failed: %d %s", status, body)
		}
		callDevice := map[string]any{"jsonrpc": "2.0", "method": method, "params": map[string]any{"_handler_id": device}}
		status, body = a.call(t, http.MethodPut, "/v2/rpc", suite.readerToken, callDevice)
		if status != http.StatusOK || !bytes.Contains(body, []byte(`"code":-32000`)) {
			t.Fatalf("workspace external dispatch did not receive a no-handler error: %d %s", status, body)
		}
		select {
		case <-messages[broadcast]:
			t.Fatal("workspace local ping was forwarded to MQTT")
		case <-messages[targeted]:
			t.Fatal("workspace call was forwarded to the external handler")
		case <-time.After(500 * time.Millisecond):
		}
		a.status(t, http.MethodPut, "/v2/rpc", suite.adminToken, callDevice, http.StatusNoContent)
		select {
		case <-messages[targeted]:
		case <-time.After(3 * time.Second):
			t.Fatal("operator notification did not reach the external handler")
		}
	})
	t.Run("spatial_processing_does_not_use_foreign_fences", func(t *testing.T) {
		a.status(t, http.MethodDelete, "/v2/providers/locations", suite.adminToken, nil, http.StatusNoContent)
		a.status(t, http.MethodPut, "/v2/providers/"+auditProviderA+"/location", suite.readerToken, auditLocation(auditProviderA, auditZoneA, t.Name()), http.StatusNoContent)
		deadline := time.Now().Add(3 * time.Second)
		ownFenceSeen := false
		for time.Now().Before(deadline) {
			// Use the operator view so filtering the tenant's results cannot mask an invalid membership.
			status, raw := a.call(t, http.MethodGet, "/v2/providers/"+auditProviderA+"/fences", suite.adminToken, nil)
			if status != http.StatusOK {
				t.Fatalf("own provider's fences returned %d", status)
			}
			if strings.Contains(string(raw), auditFenceB) {
				t.Error("A's location was evaluated against B's fence and its nested read exposed that fence")
				return
			}
			ownFenceSeen = ownFenceSeen || strings.Contains(string(raw), auditFenceA)
			time.Sleep(25 * time.Millisecond)
		}
		if !ownFenceSeen {
			t.Fatal("the provider observation never reached its own overlapping fence")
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
		a.bindTrackable(t, secondAsset)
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
		a.bindTrackable(t, secondAsset)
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
	t.Run("geometry_commit_readback_requires_exact_workspace", func(t *testing.T) {
		const route = "/v2/geometry/configuration-revisions"
		path := route + "?zone_id=" + auditZoneA + "&fence_id=" + auditFenceA
		status, body := a.call(t, http.MethodGet, path, suite.readerToken, nil)
		var receipts []gen.GeometryConfigurationRevision
		if err := json.Unmarshal(body, &receipts); err != nil || status != http.StatusOK || len(receipts) != 2 {
			t.Fatalf("read workspace geometry commits: status=%d body=%s error=%v", status, body, err)
		}
		for i, id := range []string{auditFenceA, auditZoneA} {
			receipt := receipts[i]
			if receipt.Id.String() != id || receipt.State != gen.Current || receipt.Revision == nil ||
				receipt.PayloadSha256 == nil || len(*receipt.PayloadSha256) != 64 {
				t.Fatalf("unexpected receipt: %+v", receipt)
			}
		}
		a.status(t, http.MethodGet, path, suite.ownerToken, nil, http.StatusForbidden)
		a.status(t, http.MethodGet, path, suite.adminToken, nil, http.StatusForbidden)
		a.status(t, http.MethodGet, path, "", nil, http.StatusUnauthorized)
		unknownStatus, unknown := a.call(t, http.MethodGet, path+"&fence_id="+uuid.NewString(), suite.readerToken, nil)
		foreignStatus, foreign := a.call(t, http.MethodGet, path+"&fence_id="+auditFenceB, suite.readerToken, nil)
		if unknownStatus != http.StatusNotFound || foreignStatus != unknownStatus || !bytes.Equal(unknown, foreign) {
			t.Fatalf("mixed foreign and unknown requests returned different results: %d / %d", foreignStatus, unknownStatus)
		}
		a.status(t, http.MethodGet, path+"&fence_id="+auditFenceA, suite.readerToken, nil, http.StatusBadRequest)
	})
	t.Run("geometry_write_receipts_match_committed_payload_and_tombstone", func(t *testing.T) {
		for _, fixture := range []struct {
			kind, collection, foreignID string
			payload                     map[string]any
		}{
			{"zone", "/v2/zones", auditZoneB, map[string]any{"type": "rfid", "position": pointPayload(13, 52)}},
			{"fence", "/v2/fences", auditFenceB, map[string]any{"region": pointPayload(13, 52), "radius": 4}},
		} {
			t.Run(fixture.kind, func(t *testing.T) {
				source := "formation:workspace-a:receipt-" + fixture.kind
				sourceRevision := strings.Repeat("a", 64)
				fixture.payload["foreign_id"] = source
				write := func(method, path, token string, payload any, wantStatus int) (http.Header, []byte) {
					t.Helper()
					expected, attestation := source, sourceRevision
					if method == http.MethodPost {
						expected = ""
					}
					if method == http.MethodDelete {
						attestation = ""
					}
					status, headers, body := a.callWithGeometryReceipt(t, method, path, token, expected, attestation, payload)
					if status != wantStatus {
						t.Fatalf("%s %s: got %d, want %d: %s", method, path, status, wantStatus, body)
					}
					return headers, body
				}
				readRevision := func(headers http.Header) int64 {
					t.Helper()
					revision, err := strconv.ParseInt(headers.Get("X-Hub-Geometry-Revision"), 10, 64)
					if err != nil || revision <= 0 {
						t.Fatalf("invalid geometry write revision: %v", err)
					}
					return revision
				}
				created, body := write(http.MethodPost, fixture.collection, suite.readerToken, fixture.payload, http.StatusCreated)
				var item struct {
					ID uuid.UUID `json:"id"`
				}
				if err := json.Unmarshal(body, &item); err != nil || item.ID == uuid.Nil {
					t.Fatalf("decode ordinary create response: %s (%v)", body, err)
				}
				path := fixture.collection + "/" + item.ID.String()
				same, _ := write(http.MethodPut, path, suite.readerToken, fixture.payload, http.StatusNoContent)
				digest := created.Get("X-Hub-Geometry-Payload-Sha256")
				if len(digest) != 64 || same.Get("X-Hub-Geometry-Payload-Sha256") != digest || readRevision(same) != readRevision(created) {
					t.Fatal("the idempotent write did not retain the exact recorded revision and digest")
				}
				sourceRevision = strings.Repeat("b", 64)
				attested, _ := write(http.MethodPut, path, suite.readerToken, fixture.payload, http.StatusNoContent)
				if attested.Get("X-Hub-Geometry-Payload-Sha256") != digest || readRevision(attested) <= readRevision(same) {
					t.Fatal("new source attestation did not get a fresh revision for the same payload")
				}
				repeated, _ := write(http.MethodPut, path, suite.readerToken, fixture.payload, http.StatusNoContent)
				if readRevision(repeated) != readRevision(attested) {
					t.Fatal("repeating the same source attestation advanced the revision")
				}

				fixture.payload["name"] = "Receipt test update"
				updated, _ := write(http.MethodPut, path, suite.readerToken, fixture.payload, http.StatusNoContent)
				revision := readRevision(updated)
				digestUpdated := updated.Get("X-Hub-Geometry-Payload-Sha256")
				a.status(t, http.MethodPut, path, suite.readerToken, fixture.payload, http.StatusNoContent)
				lookup := "/v2/geometry/configuration-revisions?" + fixture.kind + "_id=" + item.ID.String()
				status, current := a.call(t, http.MethodGet, lookup, suite.readerToken, nil)
				var receipts []gen.GeometryConfigurationRevision
				if err := json.Unmarshal(current, &receipts); err != nil || status != http.StatusOK || len(receipts) != 1 ||
					receipts[0].Revision == nil || *receipts[0].Revision != revision || receipts[0].PayloadSha256 == nil ||
					*receipts[0].PayloadSha256 != digestUpdated || revision <= readRevision(attested) || digestUpdated == digest ||
					receipts[0].SourceRevisionSha256 == nil || *receipts[0].SourceRevisionSha256 != sourceRevision {
					t.Fatalf("updated write receipt disagrees with scoped readback: %s (%v)", current, err)
				}
				foreign, _ := write(http.MethodPut, fixture.collection+"/"+fixture.foreignID, suite.readerToken, fixture.payload, http.StatusNotFound)
				denied, _ := write(http.MethodPut, fixture.collection+"/"+fixture.foreignID, suite.ownerToken, fixture.payload, http.StatusForbidden)
				replacement := "formation:workspace-a:reassigned-" + fixture.kind
				fixture.payload["foreign_id"] = replacement
				write(http.MethodPut, path, suite.readerToken, fixture.payload, http.StatusBadRequest)
				a.status(t, http.MethodPut, path, suite.readerToken, fixture.payload, http.StatusNoContent)
				status, current = a.call(t, http.MethodGet, lookup, suite.readerToken, nil)
				receipts = nil
				if err := json.Unmarshal(current, &receipts); err != nil || status != http.StatusOK || len(receipts) != 1 ||
					receipts[0].SourceRevisionSha256 != nil {
					t.Fatalf("ordinary changed write retained source attestation: %s (%v)", current, err)
				}
				fixture.payload["foreign_id"] = source
				staleUpdate, _ := write(http.MethodPut, path, suite.readerToken, fixture.payload, http.StatusPreconditionFailed)
				staleDelete, _ := write(http.MethodDelete, path, suite.readerToken, nil, http.StatusPreconditionFailed)
				source = replacement
				deleted, _ := write(http.MethodDelete, path, suite.readerToken, nil, http.StatusNoContent)
				missing, _ := write(http.MethodDelete, path, suite.readerToken, nil, http.StatusNotFound)
				if deleted.Get("X-Hub-Geometry-Deleted") != "true" || readRevision(deleted) <= revision ||
					deleted.Get("X-Hub-Geometry-Payload-Sha256") != "" || foreign.Get("X-Hub-Geometry-Revision") != "" ||
					denied.Get("X-Hub-Geometry-Revision") != "" || missing.Get("X-Hub-Geometry-Revision") != "" ||
					staleUpdate.Get("X-Hub-Geometry-Revision") != "" || staleDelete.Get("X-Hub-Geometry-Revision") != "" {
					t.Fatal("write receipt returned unexpected deletion or authorization evidence")
				}
				status, tombstone := a.call(t, http.MethodGet, lookup, suite.readerToken, nil)
				var deletions []gen.GeometryConfigurationRevision
				if err := json.Unmarshal(tombstone, &deletions); err != nil || status != http.StatusOK || len(deletions) != 1 ||
					deletions[0].State != gen.Deleted || deletions[0].SourceForeignId == nil || *deletions[0].SourceForeignId != replacement ||
					deletions[0].SourceRevisionSha256 != nil {
					t.Fatalf("deleted write did not retain the exact source identity: %s (%v)", tombstone, err)
				}
			})
		}
	})
	t.Run("shared_partner_source_projects_in_each_workspace", func(t *testing.T) {
		const alias = "partner-shared-source"
		const latitude = 52.0
		parties := []struct {
			provider  string
			token     string
			longitude float64
			zoneID    uuid.UUID
			projected gen.Point
		}{
			{provider: auditProviderA, token: suite.readerToken, longitude: 13},
			{provider: auditProviderB, token: suite.ownerToken, longitude: 13.00005},
		}
		origin := gen.Point{Type: "Point"}
		if err := origin.Coordinates.FromGeoJsonPosition2D(gen.GeoJsonPosition2D{0, 0}); err != nil {
			t.Fatal(err)
		}
		for i := range parties {
			party := &parties[i]
			payload := georeferencedZonePayload(latitude, party.longitude, false)
			payload["name"] = party.provider + " calibration"
			payload["foreign_id"] = alias
			status, body := a.call(t, http.MethodPost, "/v2/zones", party.token, payload)
			var zone gen.Zone
			if err := json.Unmarshal(body, &zone); err != nil || status != http.StatusCreated || zone.Id == uuid.Nil {
				t.Fatalf("create %s calibration: status=%d body=%s error=%v", party.provider, status, body, err)
			}
			party.zoneID = zone.Id
			frame, err := transform.NewLocalTransformer(zone)
			if err != nil {
				t.Fatalf("load canonical calibration for %s: %v", party.provider, err)
			}
			party.projected, err = frame.LocalToWGS84(origin)
			if err != nil {
				t.Fatalf("project the origin for %s: %v", party.provider, err)
			}
			a.status(t, http.MethodPost, "/v2/zones", party.token, payload, http.StatusConflict)
		}
		if parties[0].zoneID == parties[1].zoneID {
			t.Fatal("two workspace calibrations received the same canonical UUID")
		}
		aOrigin, errA := parties[0].projected.Coordinates.AsGeoJsonPosition2D()
		bOrigin, errB := parties[1].projected.Coordinates.AsGeoJsonPosition2D()
		if errA != nil || errB != nil || math.Abs(aOrigin[0]-bOrigin[0]) < 0.00002 {
			t.Fatalf("workspace calibrations must have distinct projected origins: A=%v B=%v", aOrigin, bOrigin)
		}
		for _, party := range parties {
			locationPath := "/v2/providers/" + party.provider + "/location"
			location := auditLocation(party.provider, alias, t.Name())
			location["provider_type"] = "uwb"
			location["crs"] = "local"
			location["position"] = pointPayload(0, 0)
			a.status(t, http.MethodPut, locationPath, party.token, location, http.StatusNoContent)

			status, body := a.call(t, http.MethodGet, locationPath+"?crs=EPSG:4326", party.token, nil)
			var got gen.Location
			if err := json.Unmarshal(body, &got); err != nil || status != http.StatusOK || got.Crs == nil || *got.Crs != "EPSG:4326" || got.Source != alias {
				t.Fatalf("project %s location: status=%d body=%s error=%v", party.provider, status, body, err)
			}
			assertPointClose(t, party.projected, got.Position, 0.000001)

			a.status(t, http.MethodPut, locationPath, suite.adminToken, location, http.StatusBadRequest)
			location["source"] = party.zoneID.String()
			a.status(t, http.MethodGet, "/v2/zones/"+party.zoneID.String(), suite.adminToken, nil, http.StatusOK)
			a.status(t, http.MethodPut, locationPath, suite.adminToken, location, http.StatusNoContent)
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

func (a *providerIsolationAudit) callWithGeometryReceipt(t *testing.T, method, path, token, expected, sourceRevision string, body any) (int, http.Header, []byte) {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, a.suite.appBaseURL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hub-Geometry-Receipt", "true")
	if expected != "" {
		req.Header.Set("X-Hub-Geometry-Expected-Foreign-Id", expected)
	}
	if sourceRevision != "" {
		req.Header.Set("X-Hub-Geometry-Source-Revision-Sha256", sourceRevision)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err = io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, response.Header, raw
}

func auditLocation(provider, zone, marker string) map[string]any {
	location := map[string]any{"provider_id": provider, "provider_type": "rfid", "source": zone,
		"position": pointPayload(13, 52), "crs": "EPSG:4326", "timestamp_generated": time.Now().UTC().Format(time.RFC3339Nano),
		"properties": map[string]any{"audit_case": marker}}
	switch provider {
	case auditProviderA:
		location["trackables"] = []string{auditTrackableA}
	case auditProviderB:
		location["trackables"] = []string{auditTrackableB}
	}
	return location
}

func prepareProviderIsolationFixture(suite *integrationSuite, request *testcontainers.ContainerRequest) error {
	const bindingPath = "/app/config/auth/provider-isolation-bindings.json"
	type binding struct {
		Issuer                 string `json:"issuer"`
		Subject                string `json:"subject"`
		WorkspaceID            string `json:"workspace_id,omitempty"`
		Operator               bool   `json:"operator,omitempty"`
		GeometryRevisionReader bool   `json:"geometry_revision_reader,omitempty"`
	}
	var bindings []binding
	subjects := make(map[string]bool)
	for _, fixture := range []struct{ token, email, workspace string }{
		{suite.readerToken, "reader@example.com", auditProviderA},
		{suite.ownerToken, "owner@example.com", auditProviderB},
		{suite.adminToken, "admin@example.com", ""},
	} {
		var claims struct {
			jwt.RegisteredClaims
			Email string `json:"email"`
		}
		// Tokens come from the disposable Dex issuer. The Hub verifies each
		// signature before using this separate issuer/subject binding table.
		if _, _, err := jwt.NewParser().ParseUnverified(fixture.token, &claims); err != nil {
			return fmt.Errorf("decode Dex fixture identity for %s: %w", fixture.email, err)
		}
		if claims.Issuer != request.Env["AUTH_ISSUER"] || !slices.Contains(claims.Audience, request.Env["AUTH_AUDIENCE"]) {
			return fmt.Errorf("invalid Dex issuer or audience for %s", fixture.email)
		}
		if claims.Email != fixture.email || claims.Subject == "" || subjects[claims.Subject] {
			return fmt.Errorf("Dex did not provide a unique exact fixture identity for %s", fixture.email)
		}
		subjects[claims.Subject] = true
		bindings = append(bindings, binding{
			Issuer: claims.Issuer, Subject: claims.Subject, WorkspaceID: fixture.workspace,
			Operator: fixture.workspace == "", GeometryRevisionReader: fixture.workspace == auditProviderA,
		})
	}
	content, err := json.Marshal(bindings)
	if err != nil {
		return err
	}
	request.Env["AUTH_SCOPE_BINDINGS_FILE"] = bindingPath
	request.Env["MQTT_TRUSTED_LOCATION_PROVIDERS"] = auditProviderA
	request.Files = append(request.Files, testcontainers.ContainerFile{
		Reader: bytes.NewReader(content), ContainerFilePath: bindingPath, FileMode: 0o444,
	})

	db, err := auditPostgres(suite.ctx, suite.postgres)
	if err != nil {
		return err
	}
	defer db.Close(suite.ctx)
	return pgx.BeginFunc(suite.ctx, db, func(tx pgx.Tx) error { return seedOwnedAuditMetadata(suite.ctx, tx) })
}

func auditPostgres(ctx context.Context, container testcontainers.Container) (*pgx.Conn, error) {
	host, err := container.Host(ctx)
	if err != nil {
		return nil, err
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return nil, err
	}
	return pgx.Connect(ctx, "postgres://postgres:postgres@"+net.JoinHostPort(host, port.Port())+"/openrtls?sslmode=disable")
}

func seedOwnedAuditMetadata(ctx context.Context, tx pgx.Tx) error {
	queries := sqlcgen.New(tx)
	fixtures := []struct{ provider, zone, trackable, fence string }{
		{auditProviderA, auditZoneA, auditTrackableA, auditFenceA}, {auditProviderB, auditZoneB, auditTrackableB, auditFenceB},
	}
	for _, fixture := range fixtures {
		payload := auditMetadataPayload(map[string]any{"id": fixture.provider, "type": "rfid"})
		if _, err := queries.CreateProvider(ctx, sqlcgen.CreateProviderParams{
			ID: fixture.provider, Type: "rfid", Payload: payload, WorkspaceID: auditWorkspace(fixture.provider),
		}); err != nil {
			return fmt.Errorf("seed owned provider %s: %w", fixture.provider, err)
		}
	}
	for _, fixture := range fixtures {
		workspace := auditWorkspace(fixture.provider)
		zone := auditMetadataPayload(map[string]any{"id": fixture.zone, "type": "rfid", "position": pointPayload(13, 52),
			"site": fixture.provider + "-site", "building": fixture.provider + "-building", "floor": 0, "properties": map[string]any{}})
		if _, err := queries.CreateZone(ctx, sqlcgen.CreateZoneParams{
			ID: auditUUID(fixture.zone), Type: "rfid", Payload: zone, WorkspaceID: workspace,
		}); err != nil {
			return fmt.Errorf("seed owned zone %s: %w", fixture.zone, err)
		}
		trackable := auditMetadataPayload(map[string]any{"id": fixture.trackable, "type": "virtual", "location_providers": []string{fixture.provider}})
		if _, err := queries.CreateTrackable(ctx, sqlcgen.CreateTrackableParams{
			ID: auditUUID(fixture.trackable), Type: "virtual", Payload: trackable, WorkspaceID: workspace,
		}); err != nil {
			return fmt.Errorf("seed owned trackable %s: %w", fixture.trackable, err)
		}
		fence := auditMetadataPayload(map[string]any{"id": fixture.fence, "region": pointPayload(13, 52), "radius": 100, "crs": "EPSG:4326"})
		if _, err := queries.CreateFence(ctx, sqlcgen.CreateFenceParams{
			ID: auditUUID(fixture.fence), Payload: fence, WorkspaceID: workspace,
		}); err != nil {
			return fmt.Errorf("seed owned fence %s: %w", fixture.fence, err)
		}
	}
	return nil
}

func auditMetadataPayload(document map[string]any) []byte {
	data, err := json.Marshal(document)
	if err != nil {
		panic(err) // The fixed fixture only contains JSON values.
	}
	return data
}

func auditWorkspace(id string) pgtype.Text { return pgtype.Text{String: id, Valid: true} }

func auditUUID(id string) pgtype.UUID { return pgtype.UUID{Bytes: uuid.MustParse(id), Valid: true} }

func (a *providerIsolationAudit) bindTrackable(t *testing.T, id string) {
	t.Helper()
	db, err := auditPostgres(t.Context(), a.suite.postgres)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(t.Context())
	var owned string
	if err := db.QueryRow(t.Context(), `UPDATE trackables SET workspace_id = $1
		WHERE id = $2 AND (workspace_id IS NULL OR workspace_id = $1) RETURNING workspace_id`, auditProviderA, auditUUID(id)).Scan(&owned); err != nil || owned != auditProviderA {
		t.Fatalf("bind shared fixture trackable %s to workspace A: %v", id, err)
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
