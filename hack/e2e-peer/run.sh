#!/bin/sh
# run.sh — prove peer sharing end to end (`make e2e-peer`): a shared route
# answers a colleague, and nothing else does. It touches no stack on this host:
# the sharing machine is a Docker daemon of its own in a container, the
# colleague is a second container, and the network between them is the mesh.
#
#   hack/e2e-peer/run.sh <proximo-linux-binary>
set -eu
[ $# -eq 1 ] || { sed -n '7p' "$0" >&2; exit 2; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
bin=$repo/$1
run=proximo-e2e-peer-$$
dind_image=docker:29-dind curl_image=curlimages/curl:latest
machine=$run-machine colleague=$run-colleague localhost=$run-localhost
peer=studio-01.mesh.internal
# Outside the default, so the second pass runs on a Stack network that moved.
subnet=10.142.0.0/24

cleanup() {
	docker rm -f -v "$colleague" "$localhost" "$machine" >/dev/null 2>&1 || true
	docker network rm "$run" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 1' INT TERM

on() { docker exec -e PROXIMO_SRC="$repo" "$machine" "$@"; }
fail() {
	echo "FAIL: $*" >&2
	on docker logs --tail 40 proximo-watcher-1 >&2 || true
	on docker logs --tail 40 proximo-traefik-1 2>&1 | grep -v '^{"Client' >&2 || true
	exit 1
}

echo "==> starting the sharing machine and the colleague"
docker network create "$run" >/dev/null
# The volume: containerd's image store cannot unpack overlay over overlay.
docker run -d --privileged --name "$machine" --network "$run" \
	-e DOCKER_TLS_CERTDIR= -v /var/lib/containerd -v "$repo":"$repo":ro \
	"$dind_image" >/dev/null
docker run -d --name "$colleague" --network "$run" --entrypoint sleep \
	"$curl_image" infinity >/dev/null
# The sharing machine's own loopback, where Traefik listens.
docker run -d --name "$localhost" --network "container:$machine" --entrypoint sleep \
	"$curl_image" infinity >/dev/null
address=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$machine")
i=0
until on docker info >/dev/null 2>&1; do
	i=$((i + 1))
	[ $i -lt 60 ] || { docker logs --tail 20 "$machine" >&2; echo "FAIL: the machine's Docker daemon did not start" >&2; exit 1; }
	sleep 1
done

echo "==> enrolling the machine at $address and starting its stack"
on ln -s "$bin" /usr/local/bin/proximo
# certutil, which `proximo trust` installs only through apt or Homebrew.
on apk add --quiet --no-progress nss-tools
on "$repo/hack/netbird-lab/ceremony.sh" studio-01 mesh.internal "$address" /root/lab
on cat /root/lab/team-root.crt | docker exec -i "$colleague" sh -c 'cat > /tmp/root.crt'

echo "==> starting the routes"
# The native `named` routers name the peer entrypoint, as spelled in traefik.yml.
docker exec -i "$machine" docker compose -p shop -f - up -d --quiet-pull <<'YAML'
services:
  shared:
    image: traefik/whoami
    labels: [proximo.hosts=shared.test, proximo.share=true]
  authed:
    image: traefik/whoami
    labels: [proximo.hosts=authed.test, proximo.share=true, "proximo.auth=alice:s3cret"]
  inspected:
    image: nginx:alpine
    labels: [proximo.hosts=inspected.test, proximo.share=true, proximo.inspect=true]
  unshared:
    image: traefik/whoami
    labels: [proximo.hosts=unshared.test]
  # One host, two apps: the path must win over the shared root on every entrypoint.
  root:
    image: traefik/whoami
    environment: [WHOAMI_NAME=root]
    labels: [proximo.hosts=split.test, proximo.share=true]
  path:
    image: traefik/whoami
    environment: [WHOAMI_NAME=path]
    labels: [proximo.hosts=split.test, proximo.share=true, proximo.path=/docs]
  tcp:
    image: traefik/whoami
    labels: [proximo.hosts=tcp.test, proximo.tcp.port=80]
  native:
    image: traefik/whoami
    labels:
      - traefik.enable=true
      - "traefik.http.routers.native.rule=Host(`native.test`)"
      - "traefik.tcp.routers.nativetcp.rule=HostSNI(`native-tcp.test`)"
      - traefik.tcp.routers.nativetcp.tls=true
      - traefik.tcp.services.nativetcp.loadbalancer.server.port=80
  named:
    image: traefik/whoami
    labels:
      - traefik.enable=true
      - "traefik.http.routers.named.rule=Host(`named.test`)"
      - "traefik.http.routers.named.entrypoints=peer,proximo"
      - "traefik.tcp.routers.namedtcp.rule=HostSNI(`named-tcp.test`)"
      - "traefik.tcp.routers.namedtcp.entrypoints=peer,proximo"
      - traefik.tcp.routers.namedtcp.tls=true
      - traefik.tcp.services.namedtcp.loadbalancer.server.port=80
YAML

# fetch <from> <address> <host> [curl args]: the body, then the status code. A
# request that gets no HTTP answer, such as a failed handshake, reads 000.
fetch() {
	from=$1 to=$2 host=$3
	shift 3
	docker exec "$from" curl -sS -m 5 -w '\n%{http_code}\n' --resolve "$host:443:$to" "$@" 2>&1 || true
}
# local_get <host> [path] / relay_get <host> [curl args]
local_get() { fetch "$localhost" 127.0.0.1 "$1" -k "https://$1${2:-/}"; }
relay_get() { h=$1; shift; fetch "$colleague" "$address" "$h" "$@"; }
code() { printf '%s\n' "$1" | tail -n 1; }

# served <what> <text the answer holds> <command...>: retried, because a new
# route answers 502 or with the default certificate for a moment.
served() {
	what=$1 text=$2 i=0
	shift 2
	until out=$("$@") && printf '%s\n' "$out" | grep -q -- "$text"; do
		i=$((i + 1))
		[ $i -lt 45 ] || fail "$what is not served: $out"
		sleep 1
	done
	echo "    served: $what"
}
# refused <what> <host> <path> [curl args]: Traefik's own 404. Anything else,
# no answer included, is a leak: a relay that is down refuses everything. Every
# leak is listed before the run fails.
leaks=
refused() {
	what=$1 host=$2 at=$3
	shift 3
	out=$(relay_get "$host" -k "https://$host$at" "$@")
	if [ "$(code "$out")" = 404 ] && printf '%s\n' "$out" | grep -q '^404 page not found'; then
		echo "    not served: $what"
	else
		echo "    LEAK: $what got $(code "$out"), want Traefik's 404: $(printf '%s\n' "$out" | head -n 1 | cut -c1-120)"
		leaks="$leaks${leaks:+, }$what"
	fi
}

verify() {
	echo "==> on the machine itself, every route answers"
	for h in unshared tcp native native-tcp; do
		served "$h.test on the loopback" '^Hostname: ' local_get "$h.test"
	done
	served "split.test on the loopback" '^Name: root$' local_get split.test /
	served "split.test/docs on the loopback, from its own container" '^Name: path$' local_get split.test /docs
	served "the dashboard on the loopback" '"routers"' local_get traefik.test /api/rawdata
	served "Traefik has read the HTTP router naming the peer entrypoint" '"named@docker"' \
		local_get traefik.test /api/http/routers/named@docker
	served "Traefik has read the TCP router naming the peer entrypoint" '"namedtcp@docker"' \
		local_get traefik.test /api/tcp/routers/namedtcp@docker

	echo "==> over the relay, the shared routes answer with a certificate the team root vouches for"
	team="--cacert /tmp/root.crt"
	for h in shared shared.shop; do
		served "$h.$peer" "^Host: $h.$peer" relay_get "$h.$peer" $team "https://$h.$peer/"
	done
	served "authed.$peer with the credential" '^Hostname: ' \
		relay_get "authed.$peer" $team -u alice:s3cret "https://authed.$peer/"
	served "authed.$peer without it is a 401" '^401$' relay_get "authed.$peer" $team "https://authed.$peer/"
	served "inspected.$peer carries the agent" data-proximo-exchange \
		relay_get "inspected.$peer" $team "https://inspected.$peer/"
	served "the entrypoint's hardening: a %00 is a 400" '^400$' \
		relay_get "shared.$peer" $team "https://shared.$peer/%00"

	echo "==> over the relay, nothing else does"
	refused "an unshared HTTP route" unshared.test /
	refused "an unshared HTTP route behind a shared name's SNI" "shared.$peer" / -H 'Host: unshared.test'
	refused "a TCP route" tcp.test /
	refused "a native HTTP route" native.test /
	refused "a native TCP route" native-tcp.test /
	refused "a native HTTP route naming the peer entrypoint" named.test /
	refused "a native TCP route naming the peer entrypoint" named-tcp.test /
	refused "the dashboard" traefik.test /dashboard/
	refused "the dashboard's API" traefik.test /api/rawdata
	[ -z "$leaks" ] || fail "reachable over the relay: $leaks"
}

verify

echo "==> moving the Stack network to $subnet"
on proximo config subnet "$subnet"
got=$(on docker network inspect proximo_default --format '{{range .IPAM.Config}}{{.Subnet}} {{end}}')
case " $got" in *" $subnet "*) ;; *) fail "proximo_default is on '$got', want $subnet" ;; esac
verify

echo "==> sharing through a gateway instead: no Peer suffix, team root or intermediate"
gateway=web.example.com
for v in intermediate team-root peer-suffix; do on proximo config unset "$v" >/dev/null; done
on proximo config gateway-suffix "$gateway"
# No systemd-resolved here, so the names cannot be resolved locally: a warning.
out=$(on proximo up 2>&1) || fail "up failed over the gateway names: $out"
case $out in *"may not open its own gateway names"*) ;; *) fail "up did not warn: $out" ;; esac
case " $(on docker ps --format '{{.Names}}' | tr '\n' ' ') " in
*peer-dns*) fail "the peer DNS service outlived the Peer suffix" ;;
*proximo-peer-relay-1*) ;;
*) fail "no peer relay" ;;
esac
# As a gateway asks: by address, so with no SNI, the name in Host, unverified.
gateway_get() { relay_get "$address" -k "https://$address/" -H "Host: $1"; }
name=shared--studio-01.$gateway
served "$name to the gateway" "^Host: $name" gateway_get "$name"
served "the root of a split host to the gateway" '^Name: root$' gateway_get "split--studio-01.$gateway"
served "its path to the gateway, from its own container" '^Name: path$' \
	relay_get "$address" -k "https://$address/docs" -H "Host: split--studio-01.$gateway"
refused "a peer name, withdrawn" "$address" / -H "Host: shared.$peer"
refused "an unshared route's gateway name" "$address" / -H "Host: unshared--studio-01.$gateway"
refused "an unshared route" "$address" / -H 'Host: unshared.test'
[ -z "$leaks" ] || fail "reachable over the relay: $leaks"
on cat /root/.proximo/tls/ca.pem | docker exec -i "$localhost" sh -c 'cat > /tmp/local-ca.pem'
served "$name on the machine itself, vouched for by its local CA" "^Host: $name" \
	fetch "$localhost" 127.0.0.1 "$name" --cacert /tmp/local-ca.pem "https://$name/"
answer() { on nslookup -port=5354 "$1" 127.0.0.1 2>/dev/null | grep -c 'Address: 127.0.0.1$'; }
[ "$(answer "$name")" = 1 ] || fail "the DNS server does not answer $name with the loopback"
[ "$(answer "shared--studio-02.$gateway")" = 0 ] || fail "the DNS server answers another machine's gateway name"

echo "OK: over the peer relay, the shared routes answer and nothing else does"
