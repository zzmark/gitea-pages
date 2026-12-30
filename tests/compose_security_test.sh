#!/usr/bin/env bash
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
audit_dir=$(mktemp -d)
trap 'rm -rf "$audit_dir"' EXIT

# There is one authoritative Compose configuration. Keeping a second copied
# example causes security defaults to drift between the two files.
test ! -e "$repo_root/docker-compose.example.yml"

mkdir -p "$audit_dir/pages"

audit_env="$audit_dir/.env"
cp "$repo_root/.env.example" "$audit_env"
cat >> "$audit_env" <<EOF
PAGES_DATA_DIR=$audit_dir/pages
PAGES_HTTP_PORT=18080
PAGES_DEPLOYER_UPSTREAM=pages-backend:9090
PAGES_UID=1234
PAGES_GID=5678
EOF

audit_config="$audit_dir/compose.json"
(
  cd "$repo_root"
  docker compose --env-file "$audit_env" config --format json > "$audit_config"
)

relative_env="$audit_dir/relative.env"
cp "$audit_env" "$relative_env"
sed -i "s|^PAGES_DATA_DIR=.*|PAGES_DATA_DIR=./tests|" "$relative_env"
relative_config="$audit_dir/relative-compose.json"
(
  cd "$repo_root"
  docker compose --env-file "$relative_env" config --format json > "$relative_config"
)

AUDIT_CONFIG="$audit_config" RELATIVE_CONFIG="$relative_config" REPO_ROOT="$repo_root" python3 - <<'PY'
import json
import os

with open(os.environ["AUDIT_CONFIG"], encoding="utf-8") as audit_file:
    config = json.load(audit_file)

services = config["services"]
nginx = services["nginx"]
deployer = services["deployer"]
with open(os.environ["RELATIVE_CONFIG"], encoding="utf-8") as relative_file:
    relative_config = json.load(relative_file)

def require(condition, message):
    if not condition:
        raise SystemExit(message)

require(nginx.get("environment", {}).get("PAGES_DEPLOYER_UPSTREAM") == "pages-backend:9090", "nginx must receive the configured Deployer upstream")

runtime_uid = "1234"
runtime_gid = "5678"

def assert_least_privilege(name, service):
    require(service.get("user") == f"{runtime_uid}:{runtime_gid}", f"{name} must run as the configured non-root user")
    require(service.get("cap_drop") == ["ALL"], f"{name} must drop every Linux capability")
    require("no-new-privileges:true" in service.get("security_opt", []), f"{name} must forbid privilege escalation")
    require(service.get("pids_limit") == 128, f"{name} must limit processes to 128")
    require(service.get("cpus"), f"{name} must set a CPU limit")
    require(service.get("mem_limit"), f"{name} must set a memory limit")

assert_least_privilege("nginx", nginx)
assert_least_privilege("deployer", deployer)
require(nginx.get("read_only") is True, "nginx must have a read-only root filesystem")
# Deployer writes temporary clones to its container layer, never to a volume.
clone_parent = "/var/cache/deployer"
deployer_mounts = [mount["target"] for mount in deployer.get("volumes", [])]
deployer_mounts += [mount.split(":", 1)[0] for mount in deployer.get("tmpfs", [])]
for target in deployer_mounts:
    target = os.path.normpath(target)
    overlap = os.path.commonpath([target, clone_parent])
    require(overlap not in (target, clone_parent), f"deployer mount {target} must not cover {clone_parent}")

require(not deployer.get("ports"), "deployer must not publish a host port")
require(deployer.get("expose") == ["8080"], "deployer must only expose its internal webhook port")

nginx_networks = set(nginx.get("networks", []))
deployer_networks = set(deployer.get("networks", []))
require("pages_frontend" in nginx_networks, "nginx must attach to a public frontend network")
require("pages_frontend" not in deployer_networks, "deployer must not attach to the public frontend network")
require(config["networks"]["pages_frontend"].get("internal") is not True, "the nginx frontend network must accept host ingress")
require(config["networks"]["pages_backend"].get("internal") is True, "the deployer backend network must remain internal")

require(not deployer.get("secrets"), "deployer must not require mounted secret files")
require(deployer.get("environment", {}).get("GITEA_API_URL") == "", "fresh deployment must work without a Gitea target")

relative_mounts = [
    mount for mount in relative_config["services"]["nginx"].get("volumes", [])
    if mount.get("target") == "/var/www/pages"
]
require(len(relative_mounts) == 1, "nginx must mount one Pages data directory")
relative_mount = relative_mounts[0]
require(relative_mount.get("type") == "bind", "Pages data must use a direct bind mount")
require(relative_mount.get("source") == os.path.join(os.environ["REPO_ROOT"], "tests"), "relative PAGES_DATA_DIR must resolve from the Compose file directory")

require("WEBHOOK_SECRET" not in deployer.get("environment", {}), "deployer must not receive a webhook secret environment value")
require("GITEA_SSH_KEY_PATH" not in deployer.get("environment", {}), "deployer must not receive an SSH key path")
require(any(mount.startswith("/tmp:") and f"uid={runtime_uid}" in mount and f"gid={runtime_gid}" in mount and "noexec" in mount for mount in deployer.get("tmpfs", [])), "deployer must have a noexec /tmp tmpfs owned by the runtime user")
require(any(mount.startswith("/tmp:") and "size=16m" in mount for mount in deployer.get("tmpfs", [])), "deployer /tmp must have a 16 MiB size limit")
require(any(mount.startswith("/tmp:") and f"uid={runtime_uid}" in mount and f"gid={runtime_gid}" in mount and "noexec" in mount for mount in nginx.get("tmpfs", [])), "nginx must have a noexec /tmp tmpfs owned by the runtime user")
require(any(mount.startswith("/var/cache/nginx:") and f"uid={runtime_uid}" in mount and f"gid={runtime_gid}" in mount and "noexec" in mount for mount in nginx.get("tmpfs", [])), "nginx must have a noexec cache tmpfs owned by the runtime user")
PY
