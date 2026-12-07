#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
compose_files=(-f docker-compose.yml -f deploy/kafka/compose.shadow.yaml -f local-hub/formation-compose.yaml)
if [[ "${1:-}" == up-k3d ]]; then
  kubectl --context k3d-formationmap get namespace formationmap >/dev/null
  docker network inspect k3d-formationmap >/dev/null
  compose_files+=(-f local-hub/formation-k3d.compose.yaml)
fi

compose() {
  docker compose -p formation-local-spatial --env-file .env.example "${compose_files[@]}" "$@"
}

provision_outbox_topics() {
  local retention="${FORMATION_OUTBOX_RETENTION_MS:-21600000}" segment=300000 topic description
  if [[ ! "$retention" =~ ^[1-9][0-9]*$ ]]; then
    printf '%s\n' 'FORMATION_OUTBOX_RETENTION_MS must be a positive number of milliseconds' >&2
    return 2
  fi
  if [[ "$retention" -lt "$segment" ]]; then segment="$retention"; fi
  for topic in formation.object-history-movement.v1 formation.object-history-audit.v1 formation.object-projection.v1; do
    compose exec -T kafka /opt/kafka/bin/kafka-topics.sh --bootstrap-server kafka:9092 \
      --create --if-not-exists --topic "$topic" --partitions 16 --replication-factor 1 \
      --config cleanup.policy=delete --config message.timestamp.type=LogAppendTime \
      --config min.insync.replicas=1 --config "retention.ms=$retention" --config "segment.ms=$segment" >/dev/null
    description="$(compose exec -T kafka /opt/kafka/bin/kafka-topics.sh --bootstrap-server kafka:9092 \
      --describe --topic "$topic")"
    awk -v topic="$topic" -v retention="$retention" -v segment="$segment" '
      $1 == "Topic:" && $2 == topic && $3 == "TopicId:" {
        split($10, configs, ",")
        for (i in configs) settings[configs[i]] = 1
        if ($6 != 16 || $8 != 1 || !settings["retention.ms=" retention] || !settings["segment.ms=" segment] ||
            !settings["cleanup.policy=delete"] || !settings["min.insync.replicas=1"] ||
            !settings["message.timestamp.type=LogAppendTime"]) exit 2
        print topic "=" $4
        found = 1
      }
      END { if (!found) exit 2 }
    ' <<< "$description" || {
      printf 'Existing Kafka topic does not match the FORMATION outbox profile: %s\n' "$topic" >&2
      return 2
    }
  done
}

link_k3d_service() {
  local name="$1" container="$2" port="$3" address
  address="$(docker inspect --format '{{(index .NetworkSettings.Networks "k3d-formationmap").IPAddress}}' "$(compose ps -q "$container")")"
  : "${address:?Compose service has no address on the FormationMap network}"
  kubectl --context k3d-formationmap -n formationmap apply -f - <<YAML
apiVersion: v1
kind: Service
metadata:
  name: $name
spec:
  ports:
    - name: tcp
      port: $port
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: $name
  labels:
    kubernetes.io/service-name: $name
    endpointslice.kubernetes.io/managed-by: formation-local-spatial
addressType: IPv4
ports:
  - name: tcp
    protocol: TCP
    port: $port
endpoints:
  - addresses: ["$address"]
    conditions:
      ready: true
YAML
}

case "${1:-}" in
  up | up-k3d)
    test -f .env || cp .env.example .env
    compose up -d --wait --wait-timeout 90 postgres
    POSTGRES_URL='postgres://postgres:postgres@127.0.0.1:25483/openrtls?sslmode=disable' just migrate-up
    compose up --build -d app
    curl -fsS --max-time 3 --retry 20 --retry-all-errors --retry-delay 1 --retry-max-time 45 http://127.0.0.1:18081/healthz >/dev/null
    HUB_ID="$(compose exec -T postgres psql -U postgres -d openrtls -Atc 'SELECT hub_id FROM hub_metadata')"
    : "${HUB_ID:?the gateway did not persist a Hub ID}"
    export HUB_ID
    compose up -d --wait --wait-timeout 90 config-relay ingress-location kalman-filter geofence
    if [[ "$1" == up-k3d ]]; then
      link_k3d_service spatial-hub app 8080
      link_k3d_service spatial-kafka kafka 9094
    fi
    ;;
  token)
    DEMO_DEX_PORT=15557 local-hub/fetch_demo_token.sh .env.example
    ;;
  outbox-topics)
    provision_outbox_topics
    ;;
  ps | logs | stop)
    compose "$@"
    ;;
  *)
    printf '%s\n' 'Usage: formation-stack.sh {up|up-k3d|token|outbox-topics|ps|logs|stop}' >&2
    exit 2
    ;;
esac
