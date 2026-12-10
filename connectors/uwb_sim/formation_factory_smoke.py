"""Verify the Hub path for six Alder Pump Works fixtures on the local stack."""

from collections import Counter, defaultdict
from datetime import datetime, timezone
import json
import os
from time import monotonic
from uuid import uuid4

import websocket

from hub_client import HubConfig, HubRESTClient, deterministic_uuid, point


FLOORS = {
    "north-ground": ("North Works", 0, 13.41),
    "south-ground": ("South Works", 0, 13.43),
    "south-upper": ("South Works", 1, 13.43),
}
ASSETS = {
    "blanks-tug": ("north-ground", 10),
    "dispatch-tug": ("north-ground", 16),
    "parts-cart": ("south-ground", 10),
    "test-cart": ("south-upper", 16),
    "housing-truck": (None, 0),
    "totes-truck": (None, 1),
}
PROVIDERS = {"uwb": "alder-pump-uwb", "gps": "alder-pump-gps"}


def fixture_id(kind, name):
    return deterministic_uuid(kind, f"alder-pump-works:{name}")


def zone_id(level):
    return fixture_id("zone", level)


def fence_payload(level, left, right):
    ring = [[left, 4], [right, 4], [right, 24], [left, 24], [left, 4]]
    return {
        "id": fixture_id("fence", level),
        "foreign_id": f"alder-pump-{level}",
        "name": f"Alder Pump Works {level} work cell",
        "crs": "local",
        "zone_id": zone_id(level),
        "floor": FLOORS[level][1],
        "exit_delay": 0,
        "region": {"type": "Polygon", "coordinates": [ring]},
    }


def seed(client):
    for kind, provider in PROVIDERS.items():
        client.ensure_provider(provider, kind, f"Alder Pump Works {kind.upper()}")
    for level, (site, floor, longitude) in FLOORS.items():
        client.ensure_zone(zone_id(level), {
            "id": zone_id(level), "type": "uwb", "name": f"{site} level {floor}",
            "site": site, "building": site, "floor": floor,
            "ground_control_points": [
                [longitude, 52.51], [0, 0],
                [longitude + 0.0015, 52.51], [100, 0],
                [longitude + 0.0015, 52.511], [100, 100],
                [longitude, 52.511], [0, 100],
            ],
        })
        client.ensure_fence(fixture_id("fence", level), fence_payload(level, 27, 45))
    for name, (level, _) in ASSETS.items():
        kind = "uwb" if level else "gps"
        client.ensure_trackable(fixture_id("asset", name), name, PROVIDERS[kind])


def locations(x, gps_step, lift=False, north_only=False):
    captured = datetime.now(timezone.utc).isoformat()
    result = []
    for name, (level, lane) in ASSETS.items():
        if north_only and level != "north-ground":
            continue
        if name == "parts-cart" and lift:
            level = "south-upper"
        kind = "uwb" if level else "gps"
        location = {
            "source": zone_id(level) if level else name,
            "provider_type": kind, "provider_id": PROVIDERS[kind],
            "trackables": [fixture_id("asset", name)], "timestamp_generated": captured,
            "accuracy": 0.15 if level else 3.0,
        }
        if level:
            location.update(crs="local", floor=FLOORS[level][1], position=point(x, lane))
        else:
            location.update(crs="EPSG:4326",
                            position=point(13.41 + 0.004 * gps_step + 0.001 * lane, 52.509 + 0.0004 * lane))
        result.append(location)
    return result


class Observation:
    def __init__(self, socket, token):
        self.socket = socket
        self.token = token
        self.acknowledgements = set()
        self.transitions = Counter()
        self.motions = defaultdict(set)
        self.subscribed = set()

    def send(self, event, topic, **data):
        params = {"token": self.token, **data.pop("params", {})}
        self.socket.send(json.dumps(dict(event=event, topic=topic, params=params, **data)))

    def receive(self, duration):
        deadline = monotonic() + duration
        while (remaining := deadline - monotonic()) > 0:
            self.socket.settimeout(remaining)
            try:
                message = json.loads(self.socket.recv())
            except websocket.WebSocketTimeoutException:
                return
            topic = message.get("topic")
            match message["event"]:
                case "error":
                    raise RuntimeError(f"Hub WebSocket error: {message}")
                case "accepted":
                    self.acknowledgements.add(message["params"]["request_id"])
                case "subscribed":
                    self.subscribed.add(topic)
                case "message":
                    for record in message.get("payload", []):
                        if topic == "fence_events":
                            self.transitions[record["trackable_id"], record["fence_id"], record["event_type"]] += 1
                        if topic == "trackable_motions":
                            location = record["location"]
                            if location["crs"] != "EPSG:4326":
                                raise RuntimeError(f"Default motion subscription returned {location['crs']}")
                            self.motions[record["id"]].add((location.get("floor"), tuple(location["position"]["coordinates"])))

    def phase(self, x, gps_step, **options):
        for _ in range(10):
            request_id = str(uuid4())
            self.send("message", "location_updates", params={"request_id": request_id},
                      payload=locations(x, gps_step, **options))
            self.receive(0.35)
            if request_id not in self.acknowledgements:
                self.receive(4)
            if request_id not in self.acknowledgements:
                raise RuntimeError("Kafka did not acknowledge a location batch")


def expected_visit(counts, name, level):
    for event_type in ("region_entry", "region_exit"):
        counts[fixture_id("asset", name), fixture_id("fence", level), event_type] += 1


def main():
    token = os.environ.get("HUB_TOKEN")
    if not token:
        raise SystemExit("HUB_TOKEN is required")
    base = os.environ.get("HUB_HTTP_URL", "http://127.0.0.1:18081")
    config = HubConfig(os.environ.get("HUB_WS_URL", "ws://127.0.0.1:18081/v2/ws/socket"), base, token)
    client = HubRESTClient(config)
    seed(client)

    socket = websocket.create_connection(config.ws_url, timeout=5)
    observed = Observation(socket, token)
    try:
        for topic in ("trackable_motions", "fence_events"):
            observed.send("subscribe", topic)
        observed.receive(1)
        if observed.subscribed != {"trackable_motions", "fence_events"}:
            raise RuntimeError(f"Missing fixture subscriptions: {observed.subscribed}")

        observed.phase(6, 0)
        observed.receive(2)
        observed.transitions.clear()
        observed.phase(35, 1)
        observed.phase(76, 2)
        observed.phase(76, 3, lift=True)
        observed.phase(35, 4, lift=True)
        observed.phase(6, 5, lift=True)
        observed.receive(2)

        expected = Counter()
        for name, (level, _) in ASSETS.items():
            if level:
                expected_visit(expected, name, level)
                expected_visit(expected, name, "south-upper" if name == "parts-cart" else level)
            samples = observed.motions[fixture_id("asset", name)]
            if len({position for _, position in samples}) < 2:
                raise RuntimeError(f"Expected motion at more than one position for {name}: {samples}")
        floors = {floor for floor, _ in observed.motions[fixture_id("asset", "parts-cart")]}
        if floors != {0, 1}:
            raise RuntimeError(f"Parts cart did not move between both floors: {floors}")
        if observed.transitions != expected:
            raise RuntimeError(f"Floor transitions differed. Missing {expected - observed.transitions}; extra {observed.transitions - expected}")

        client.ensure_fence(fixture_id("fence", "north-ground"),
                            fence_payload("north-ground", 52, 68))
        observed.phase(6, 0, north_only=True)
        observed.phase(35, 0, north_only=True)
        if observed.transitions != expected:
            raise RuntimeError("A tug entered the old work cell after its boundary moved")
        observed.phase(60, 0, north_only=True)
        observed.phase(90, 0, north_only=True)
        observed.receive(2)
        for name in ("blanks-tug", "dispatch-tug"):
            expected_visit(expected, name, "north-ground")
        if observed.transitions != expected:
            raise RuntimeError(f"Edited fence transitions differed. Missing {expected - observed.transitions}; extra {observed.transitions - expected}")
    finally:
        socket.close()
    print(f"PASS: {len(observed.acknowledgements)} committed batches, six moving assets, "
          f"both lift floors, {sum(observed.transitions.values())} floor-scoped transitions and an edited fence")


if __name__ == "__main__":
    main()
