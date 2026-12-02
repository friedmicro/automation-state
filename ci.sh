#!/usr/bin/env bash
set -euo pipefail

clone_args=(--depth 1)
if [[ -n "${BRANCH:-}" ]]; then
  clone_args+=(--branch "$BRANCH")
fi
git clone "${clone_args[@]}" http://git.friedmicro-lab.org/Homelab_Infra_Prod/automation-state.git src
cd src
go mod download
go build -o ../automationstate .
cd ..

/tools/garage-upload.sh automationstate automationstate automationstate >/dev/null
./docker.sh automationstate service "${BRANCH:-}" "${NAMESPACE:-}"
