package stream

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
)

func (d *Delivery) deliverCollision(service *hub.Service, record *kgo.Record) error {
	var transition streampb.CollisionTransition
	if err := proto.Unmarshal(record.Value, &transition); err != nil {
		return err
	}
	left, right := transition.Left, transition.Right
	if left.GetOriginHubId() != d.hubID {
		return nil
	}
	if err := validatePairSamples(left, right); err != nil {
		return err
	}
	if !bytes.Equal(record.Key, collisionPairKey(left, right)) {
		return fmt.Errorf("misplaced collision transition")
	}
	var event gen.CollisionEvent
	if err := json.Unmarshal(transition.CollisionEventJson, &event); err != nil {
		return err
	}
	if len(event.Collisions) != 2 {
		return fmt.Errorf("collision event must contain two participants")
	}
	first, second := event.Collisions[0].Id.String(), event.Collisions[1].Id.String()
	leading, trailing := left, right
	if first == right.TrackableId {
		leading, trailing = right, left
	}
	if first != leading.TrackableId || second != trailing.TrackableId {
		return fmt.Errorf("collision event participants differ from the committed pair")
	}
	var location gen.Location
	if err := json.Unmarshal(leading.LocationJson, &location); err != nil {
		return err
	}
	workspace := leading.WorkspaceId
	if workspace != "" {
		var other struct {
			ProviderID string `json:"provider_id"`
		}
		if err := json.Unmarshal(trailing.LocationJson, &other); err != nil {
			return err
		}
		if location.ProviderId != workspace || other.ProviderID != workspace {
			return fmt.Errorf("collision locations do not match the committed workspace")
		}
	}
	return service.ApplyStreamCollision(event, gen.TrackableMotion{Id: leading.TrackableId, Location: location}, workspace)
}
