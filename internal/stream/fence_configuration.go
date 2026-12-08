package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/google/uuid"
)

type fenceConfiguration struct {
	zones       map[string]gen.Zone
	fences      map[string]gen.Fence
	zoneOwners  map[string]string
	fenceOwners map[string]string
	catalog     *hub.FenceCatalog
	owned       map[string]*hub.FenceCatalog
}

var emptyFenceCatalog = hub.NewFenceCatalog(nil, nil)

func (f *fenceConfiguration) catalogForWorkspace(workspace string) *hub.FenceCatalog {
	if workspace == "" {
		return f.catalog
	}
	if catalog := f.owned[workspace]; catalog != nil {
		return catalog
	}
	return emptyFenceCatalog
}

func loadFenceConfiguration(ctx context.Context, q *sqlcgen.Queries, includeFences bool) (*fenceConfiguration, error) {
	zones, err := q.ListZones(ctx)
	if err != nil {
		return nil, err
	}
	geometry := &fenceConfiguration{zones: make(map[string]gen.Zone, len(zones))}
	for _, row := range zones {
		id := row.ID.String()
		var zone gen.Zone
		if err := decodeFenceResource(id, row.Payload, &zone); err != nil {
			return nil, err
		}
		geometry.zones[id] = zone
		setWorkspace(&geometry.zoneOwners, id, row.WorkspaceID.String)
	}
	if includeFences {
		fences, err := q.ListFences(ctx)
		if err != nil {
			return nil, err
		}
		geometry.fences = make(map[string]gen.Fence, len(fences))
		for _, row := range fences {
			id := row.ID.String()
			var fence gen.Fence
			if err := decodeFenceResource(id, row.Payload, &fence); err != nil {
				return nil, err
			}
			geometry.fences[id] = fence
			setWorkspace(&geometry.fenceOwners, id, row.WorkspaceID.String)
		}
	}
	geometry.rebuild()
	return geometry, nil
}

func decodeFenceResource(id string, payload []byte, resource any) error {
	identifier, err := uuid.Parse(id)
	if err != nil {
		return fmt.Errorf("invalid spatial resource ID %q: %w", id, err)
	}
	if err := json.Unmarshal(payload, resource); err != nil {
		return fmt.Errorf("decode spatial resource %s: %w", id, err)
	}
	switch value := resource.(type) {
	case *gen.Zone:
		value.Id = identifier
	case *gen.Fence:
		value.Id = identifier
	}
	return nil
}

func (f *fenceConfiguration) withChanges(changes []locatingChange) *fenceConfiguration {
	next := *f
	updateZones, updateFences := false, false
	for _, change := range changes {
		switch change.kind {
		case "zone":
			if !updateZones {
				next.zones = maps.Clone(next.zones)
				next.zoneOwners = maps.Clone(next.zoneOwners)
				updateZones = true
			}
			if change.remove {
				delete(next.zones, change.id)
				delete(next.zoneOwners, change.id)
			} else {
				next.zones[change.id] = change.zone
				setWorkspace(&next.zoneOwners, change.id, change.workspace)
			}
		case "fence":
			if !updateFences {
				next.fences = maps.Clone(next.fences)
				next.fenceOwners = maps.Clone(next.fenceOwners)
				updateFences = true
			}
			if change.remove {
				delete(next.fences, change.id)
				delete(next.fenceOwners, change.id)
			} else {
				next.fences[change.id] = change.fence
				setWorkspace(&next.fenceOwners, change.id, change.workspace)
			}
		}
	}
	if !updateZones && !updateFences {
		return f
	}
	next.rebuild()
	return &next
}

func (f *fenceConfiguration) rebuild() {
	// Order construction so overlapping bounds have repeatable indexing behavior.
	zones := make(map[string][]gen.Zone)
	for _, id := range slices.Sorted(maps.Keys(f.zones)) {
		owner := f.zoneOwners[id]
		zones[owner] = append(zones[owner], f.zones[id])
	}
	fences := make(map[string][]gen.Fence)
	for _, id := range slices.Sorted(maps.Keys(f.fences)) {
		owner := f.fenceOwners[id]
		fences[owner] = append(fences[owner], f.fences[id])
	}
	f.catalog = hub.NewFenceCatalog(zones[""], fences[""])
	f.owned = make(map[string]*hub.FenceCatalog)
	for owner, ownedZones := range zones {
		if owner != "" {
			f.owned[owner] = hub.NewFenceCatalog(ownedZones, fences[owner])
		}
	}
	for owner, ownedFences := range fences {
		if owner != "" && f.owned[owner] == nil {
			f.owned[owner] = hub.NewFenceCatalog(nil, ownedFences)
		}
	}
}
