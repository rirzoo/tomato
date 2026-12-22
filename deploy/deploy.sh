#!/bin/bash
# Puts the backend on the Google Cloud server. Needs gcloud, Docker and .env.cloud.
#
#   deploy/deploy.sh             build this folder and release it
#   deploy/deploy.sh VERSION     go back to a version already on the server
#   deploy/deploy.sh charts      open Grafana (localhost:3000) and Prometheus (localhost:9091)
#   deploy/deploy.sh ssh CMD     run a command on the server
#
# .env.cloud holds the same settings as .env.example, plus:
#   PROJECT, ZONE          the Google Cloud project and the server's zone
#   SITE_ADDRESS, DB_HOST  "url" (without https://) and "db_private_ip" from: terraform output
#   DB_MAX_CONNS=15        so that 4 processes stay under the database's limit
#
# Going back does not undo database changes, so migrations must only add things.
set -euo pipefail
cd "$(dirname "$0")/.."
source .env.cloud # PROJECT, ZONE and the app's settings

server() { gcloud compute ssh tomato --project "$PROJECT" --zone "$ZONE" --tunnel-through-iap --quiet "$@"; }

case "${1:-}" in
charts)
	echo "Open http://localhost:3000 (user admin). Press Ctrl+C to stop."
	server -- -N -L 3000:localhost:3000 -L 9091:localhost:9091
	exit ;;
ssh)
	server --command "${*:2}"
	exit ;;
"")
	version=$(git rev-parse --short HEAD)
	# Uncommitted changes: add the time, so each release still has its own name.
	[ -z "$(git status --porcelain)" ] || version+="-$(date +%m%d-%H%M%S)"

	docker build --build-arg GOFLAGS=-p=2 -t "tomato-live:$version" .
	docker save "tomato-live:$version" | gzip | server --command "sudo docker load"

	# Each version keeps its own files. The server's .env holds secrets, so only root can read it.
	release=/opt/tomato/$version
	tar cz compose.yaml compose.cloud.yaml deploy | server --command "sudo mkdir -p $release && sudo tar xz --no-same-owner -C $release"
	{ cat .env.cloud; echo "TAG=$version"; echo "COMPOSE_FILE=compose.yaml:compose.cloud.yaml"; } |
		server --command "sudo sh -c 'umask 077; cat > $release/.env'"
	;;
*)
	version=$1 ;;
esac

server --command "sudo sh -ec 'cd /opt/tomato/$version; docker compose up -d --no-build --remove-orphans; ln -sfn /opt/tomato/$version /opt/tomato/current'"

for _ in {1..30}; do
	if curl -fsS -m 5 "https://$SITE_ADDRESS/health"; then
		echo; echo "Version $version is live at https://$SITE_ADDRESS"
		exit
	fi
	sleep 2
done
echo "Version $version is not answering. Go back with: deploy/deploy.sh VERSION" >&2
exit 1
