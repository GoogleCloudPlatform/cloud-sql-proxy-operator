#!/usr/bin/env bash

# Copyright 2025 Google LLC.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http=//www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Set SCRIPT_DIR to the current directory of this file.
SCRIPT_DIR=$(cd -P "$(dirname "$0")" >/dev/null 2>&1 && pwd)
SCRIPT_FILE="${SCRIPT_DIR}/$(basename "$0")"

##
## Local Development
##
## These functions should be used to run the local development process
##

## clean - Cleans the build output
function clean() {
  make clean
}

## build - Builds the project without running tests or pushing the container image
function build() {
  if which docker ; then
    make build_docker_local
  else
    make generate
  fi
}

## test - Runs local unit tests.
function test() {
  make test
}

## e2e - Runs end-to-end integration tests.
function e2e() {
  if [[ ! -f .envrc ]] ; then
    write_e2e_env .envrc
  fi
  source .envrc
  make e2e_test
}

## e2e_gotest - Runs only the e2e Go test suite against the already deployed cluster.
function e2e_gotest() {
  make e2e_test_run_gotest
}

## e2e_gotest_single - Runs a single e2e test by regex pattern.
function e2e_gotest_single() {
  USE_GKE_E2E_AUTH_PLUGIN=True \
    TEST_INFRA_JSON="$PWD/bin/testinfra.json" \
    go test --count=1 -v -race ./tests/... -run "$1"
}

## e2e_logs - Fetches logs from the operator controller manager in the e2e cluster.
function e2e_logs() {
  USE_GKE_E2E_AUTH_PLUGIN=True bin/kubectl --kubeconfig=bin/e2e-kubeconfig.yaml logs -n cloud-sql-proxy-operator-system deployment/cloud-sql-proxy-operator-controller-manager --tail=200 "$@"
}

## e2e_status - Checks pod and service status in the e2e clusters.
function e2e_status() {
  echo "=== Public E2E Cluster ==="
  USE_GKE_E2E_AUTH_PLUGIN=True bin/kubectl --kubeconfig=bin/e2e-kubeconfig.yaml get pods,svc,crd -A
  echo "=== Private E2E Cluster ==="
  USE_GKE_E2E_AUTH_PLUGIN=True bin/kubectl --kubeconfig=bin/e2e-private-kubeconfig.yaml get pods,svc,crd -A
}

## kubectl_cmd - Runs kubectl on the public e2e cluster.
function kubectl_cmd() {
  USE_GKE_E2E_AUTH_PLUGIN=True bin/kubectl --kubeconfig=bin/e2e-kubeconfig.yaml "$@"
}

## kubectl_private_cmd - Runs kubectl on the private e2e cluster.
function kubectl_private_cmd() {
  USE_GKE_E2E_AUTH_PLUGIN=True bin/kubectl --kubeconfig=bin/e2e-private-kubeconfig.yaml "$@"
}

## e2e_setup - Runs infrastructure setup for e2e tests.
function e2e_setup() {
  if [[ ! -f .envrc ]] ; then
    write_e2e_env .envrc
  fi
  source .envrc
  make e2e_setup
}

## e2e_deploy - Deploys CRD and operator to both e2e clusters.
function e2e_deploy() {
  if [[ ! -f .envrc ]] ; then
    write_e2e_env .envrc
  fi
  source .envrc
  make e2e_build_deploy
}

function get_golang_tool() {
  name="$1"
  github_repo="$2"
  package="$3"

  # Download goimports tool
  version=$(curl -s "https://api.github.com/repos/$github_repo/tags" | jq -r '.[].name' | head -n 1)
  mkdir -p "$SCRIPT_DIR/.tools"
  cmd="$SCRIPT_DIR/.tools/$name"
  versioned_cmd="$SCRIPT_DIR/.tools/$name-$version"
  if [[ ! -f "$versioned_cmd" ]] ; then
    GOBIN="$SCRIPT_DIR/.tools" go install "$package@$version"
    mv "$cmd" "$versioned_cmd"
    if [[ -f "$cmd" ]] ; then
      unlink "$cmd"
    fi
    ln -s "$versioned_cmd" "$cmd"
  fi
}

## fix - Fixes code format.
function fix() {
  # run code formatting
  get_golang_tool 'goimports' 'golang/tools' 'golang.org/x/tools/cmd/goimports'
  ".tools/goimports" -w .
  go mod tidy
  go fmt ./...
}

## lint - runs the linters
function lint() {
  # run lint checks
  get_golang_tool 'golangci-lint' 'golangci/golangci-lint' 'github.com/golangci/golangci-lint/v2/cmd/golangci-lint'
  ".tools/golangci-lint" run --timeout 3m

  # Check the commit includes a go.mod that is fully
  # up to date.
  fix
  if [[ -d "$SCRIPT_DIR/.git" ]] ; then
    git diff --exit-code
  fi
}

## deps - updates project dependencies to latest
function deps() {
  # Remove all indirect deps
  grep -v '// indirect' go.mod > go.mod.tmp
  rm go.mod
  mv go.mod.tmp go.mod

  # Update deps
  go get -t -u ./...
  go mod tidy

  # Update the image label in the dockerfiles
  for n in Dockerfile Dockerfile-operator ; do
    dockerfile_from_deps "$n"
  done
}

# find
function dockerfile_from_deps() {
  # FROM gcr.io/distroless/static:nonroot@sha256:627d6c5a23ad24e6bdff827f16c7b60e0289029b0c79e9f7ccd54ae3279fb45f
  # curl -X GET https://gcr.io/v2/distroless/static/manifests/nonroot
  file=$1

  # Get the last FROM statement from the dockerfile
  # those ar
  fromLine=$(grep "FROM" $1 | tail -n1)
  imageUrl="${fromLine#FROM *}"

  # If the image URL does not contain a hash, then don't do anything.
  if [[ $imageUrl != *@* ]] ; then
    echo "Image does not contain a digest, ignoring"
    return
  fi

  oldDigest="${imageUrl#*@}" #after the '@'
  imageWithoutHash="${imageUrl%%@sha256*}" #before the '@sha256'
  imageName="${imageWithoutHash%%:*}" #before the ':'

  imageLabel="${imageWithoutHash#*:}" #after the ':'
  # If none found, use "latest" as the label
  if [[ "$imageLabel" == "$imageName" ]] ; then
    imageLabel=latest
  fi

  local acceptHeader="application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
  local curlArgs=(-fsIL -H "Accept: $acceptHeader")
  local manifestUrl=""
  local docker_io_token=""
  local digest=""

  imageRepo="${imageName%%/*}" #first part of the image name path, may be a repo hostname
  if [[ "$imageRepo" == *.* ]]; then
    imageName="${imageName#*/}" # trim repo name host from imageName
    manifestUrl="https://${imageRepo}/v2/${imageName}/manifests/${imageLabel}"
  else
    # registry-1.docker.io requires a token; official images live under library/
    if [[ "$imageName" != */* ]]; then
      imageName="library/${imageName}"
    fi
    docker_io_token=$(curl -fsS "https://auth.docker.io/token?service=registry.docker.io&scope=repository:${imageName}:pull" | jq -r '.token // empty' || true)
    if [[ -z "$docker_io_token" ]] ; then
      echo "Failed to obtain Docker Hub token for $imageWithoutHash"
      return 1
    fi
    manifestUrl="https://registry-1.docker.io/v2/${imageName}/manifests/${imageLabel}"
    curlArgs+=(-H "Authorization: Bearer $docker_io_token")
  fi

  digest=$(curl "${curlArgs[@]}" "$manifestUrl" | tr -d '\r' | \
    awk 'tolower($0) ~ /^docker-content-digest:/ { sub(/^[^:]*:[[:space:]]*/, ""); d=$0 } END { if (d != "") print d }' || true)

  if [[ "$digest" != sha256:* ]] ; then
    echo "Failed to resolve digest for $imageWithoutHash"
    return 1
  fi

  if [[ "$oldDigest" == "$digest" ]] ; then
    echo "No update to image to $file"
  else
    echo "Updating docker image to $file to $digest"
    if [[ $(uname) == "Darwin" ]] ; then
      sed -i '' "s/$oldDigest/$digest/g" "$file"
    else
      sed -i "s/$oldDigest/$digest/g" "$file"
    fi
  fi

}

# write_e2e_env - Loads secrets from the gcloud project and writes
#     them to target/e2e.env to run e2e tests.
function write_e2e_env(){
  # All secrets used by the e2e tests in the form <env_name>=<secret_name>
  secret_vars=(
    MYSQL_CONNECTION_NAME=MYSQL_CONNECTION_NAME
    MYSQL_USER=MYSQL_USER
    MYSQL_PASS=MYSQL_PASS
    MYSQL_DB=MYSQL_DB
    MYSQL_MCP_CONNECTION_NAME=MYSQL_MCP_CONNECTION_NAME
    MYSQL_MCP_PASS=MYSQL_MCP_PASS
    POSTGRES_CONNECTION_NAME=POSTGRES_CONNECTION_NAME
    POSTGRES_USER=POSTGRES_USER
    POSTGRES_USER_IAM=POSTGRES_USER_IAM
    POSTGRES_PASS=POSTGRES_PASS
    POSTGRES_DB=POSTGRES_DB
    POSTGRES_CAS_CONNECTION_NAME=POSTGRES_CAS_CONNECTION_NAME
    POSTGRES_CAS_PASS=POSTGRES_CAS_PASS
    POSTGRES_CUSTOMER_CAS_CONNECTION_NAME=POSTGRES_CUSTOMER_CAS_CONNECTION_NAME
    POSTGRES_CUSTOMER_CAS_PASS=POSTGRES_CUSTOMER_CAS_PASS
    POSTGRES_CUSTOMER_CAS_DOMAIN_NAME=POSTGRES_CUSTOMER_CAS_DOMAIN_NAME
    POSTGRES_MCP_CONNECTION_NAME=POSTGRES_MCP_CONNECTION_NAME
    POSTGRES_MCP_PASS=POSTGRES_MCP_PASS
    SQLSERVER_CONNECTION_NAME=SQLSERVER_CONNECTION_NAME
    SQLSERVER_USER=SQLSERVER_USER
    SQLSERVER_PASS=SQLSERVER_PASS
    SQLSERVER_DB=SQLSERVER_DB
    IMPERSONATED_USER=IMPERSONATED_USER
  )

  if [[ -z "$TEST_PROJECT" ]] ; then
    echo "Set TEST_PROJECT environment variable to the project containing"
    echo "the e2e test suite secrets."
    exit 1
  fi

  echo "Getting test secrets from $TEST_PROJECT into $1"
  {
  for env_name in "${secret_vars[@]}" ; do
    env_var_name="${env_name%%=*}"
    secret_name="${env_name##*=}"
    set -x
    val=$(gcloud secrets versions access latest --project "$TEST_PROJECT" --secret="$secret_name")
    echo "export $env_var_name='$val'"
  done
  } > "$1"

}

## help - prints the help details
##
function help() {
   # This will print the comments beginning with ## above each function
   # in this file.

   echo "build.sh <command> <arguments>"
   echo
   echo "Commands to assist with local development and CI builds."
   echo
   echo "Commands:"
   echo
   grep -e '^##' "$SCRIPT_FILE" | sed -e 's/##/ /'
}

set -euo pipefail

# Check CLI Arguments
if [[ "$#" -lt 1 ]] ; then
  help
  exit 1
fi

cd "$SCRIPT_DIR"

"$@"

