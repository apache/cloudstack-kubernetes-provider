#!/usr/bin/env bash
# Licensed to the Apache Software Foundation (ASF) under one
# or more contributor license agreements.  See the NOTICE file
# distributed with this work for additional information
# regarding copyright ownership.  The ASF licenses this file
# to you under the Apache License, Version 2.0 (the
# "License"); you may not use this file except in compliance
# with the License.  You may obtain a copy of the License at
#
#   http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing,
# software distributed under the License is distributed on an
# "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
# KIND, either express or implied.  See the License for the
# specific language governing permissions and limitations
# under the License.

# Upgrades the CCM from a single-replica Deployment, the kind deployment.yaml
# used to ship, the way the README says: apply the DaemonSet, then delete the
# Deployment. It does so twice: from a Deployment on the pod network, as in
# v1.3.0 and earlier, and from one on the host network. Each time it checks
# that the Deployment keeps the leader lease until it is deleted, and that a
# DaemonSet pod takes it over after. Leaves the DaemonSet running with leader
# election on. Run it after 40-ccm-deploy.sh.

set -euo pipefail
source "$(dirname "${BASH_SOURCE[0]}")/env.sh"
source "${E2E_ROOT}/lib/log.sh"
source "${E2E_ROOT}/lib/ccm.sh"

ns=kube-system
selector=k8s-app=cloud-controller-manager

lease_holder() {
    kubectl -n "$ns" get lease cloud-controller-manager -o jsonpath='{.spec.holderIdentity}'
}
lease_held() {
    [[ -n "$(lease_holder)" ]]
}
lease_taken_over() {
    local holder
    holder="$(lease_holder)"
    [[ -n "$holder" && "$holder" != "$old_holder" ]]
}
# DaemonSet pods carry controller-revision-hash; Deployment pods carry pod-template-hash.
daemonset_pods() {
    kubectl -n "$ns" get pods -l "${selector},controller-revision-hash" "$@"
}
daemonset_pod_created() {
    [[ -n "$(daemonset_pods -o name)" ]]
}

# deployment_manifest <pod-network|host-network>
deployment_manifest() {
    ccm_manifest true |
        jq --arg network "$1" '.items |= map(if .kind != "DaemonSet" then . else
                .kind = "Deployment"
                | .spec.replicas = 1
                | .spec.strategy = {type: "RollingUpdate", rollingUpdate: {maxSurge: 0, maxUnavailable: 1}}
                | if $network == "host-network" then . else
                    .spec.template.spec |= (del(.hostNetwork, .dnsPolicy, .affinity) | del(.containers[0].ports))
                  end
            end)'
}

# upgrade_from <pod-network|host-network>
upgrade_from() {
    local network=$1 expected_phase phase logs new_pod
    log "replacing the CCM with a Deployment on the ${network/-/ }"
    kubectl -n "$ns" delete daemonset,deployment cloud-controller-manager --ignore-not-found
    kubectl -n "$ns" wait --for=delete pod -l "$selector" --timeout=120s
    # A holder left by an earlier run would pass for the Deployment's.
    kubectl -n "$ns" delete lease cloud-controller-manager --ignore-not-found

    deployment_manifest "$network" | kubectl apply -f -
    kubectl -n "$ns" rollout status deployment/cloud-controller-manager --timeout=180s
    wait_for 120 2 "the Deployment's pod to take the leader lease" lease_held
    old_holder="$(lease_holder)"
    log "lease held by ${old_holder}"

    log "applying the DaemonSet next to the Deployment"
    ccm_manifest true | kubectl apply -f -
    wait_for 60 2 "the DaemonSet's pod to be created" daemonset_pod_created
    # Give the scheduler time to place the pod, and the lease a chance to move.
    sleep 30
    kubectl -n "$ns" get pods -l "$selector" -o wide >&2
    [[ "$(lease_holder)" == "$old_holder" ]] ||
        die "the lease moved to $(lease_holder) while the Deployment was running"
    # On the host network the Deployment's pod holds port 10258 on the
    # control-plane node; on the pod network the DaemonSet's pod runs as a standby.
    expected_phase=Running
    [[ "$network" == "host-network" ]] && expected_phase=Pending
    phase="$(daemonset_pods -o jsonpath='{.items[*].status.phase}')"
    [[ "$phase" == "$expected_phase" ]] ||
        die "expected the DaemonSet's pod to be ${expected_phase}, got: ${phase}"
    log "the Deployment keeps the lease and the DaemonSet's pod is ${phase}, as expected"

    log "deleting the Deployment"
    kubectl -n "$ns" delete deployment cloud-controller-manager
    kubectl -n "$ns" rollout status daemonset/cloud-controller-manager --timeout=180s
    wait_for 120 2 "a DaemonSet pod to take the leader lease" lease_taken_over
    new_pod="$(daemonset_pods -o jsonpath='{.items[0].metadata.name}')"
    logs="$(kubectl -n "$ns" logs "$new_pod")"
    grep -qF "successfully acquired lease ${ns}/cloud-controller-manager" <<<"$logs" ||
        die "${new_pod} did not log taking the lease"
    log "upgraded from the ${network/-/ }: ${new_pod} holds the lease as $(lease_holder)"
}

upgrade_from pod-network
upgrade_from host-network
