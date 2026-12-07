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
  ps | logs | stop)
    compose "$@"
    ;;
  *)
    printf '%s\n' 'Usage: formation-stack.sh {up|up-k3d|token|ps|logs|stop}' >&2
    exit 2
    ;;
esac
