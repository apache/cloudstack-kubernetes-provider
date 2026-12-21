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

# This file is sourced, not executed.
# shellcheck shell=bash

# ccm_manifest <leader-elect>
# Prints deployment.yaml as a List with the CCM DaemonSet changed for e2e: the
# local image, --leader-elect=<leader-elect>, verbose logs, and enough CPU that
# informer startup is not throttled on shared runners.
ccm_manifest() {
    kubectl create --dry-run=client -o json -f "${REPO_ROOT}/deployment.yaml" |
        jq -s --arg image "$CCM_IMAGE" --arg leader_elect "$1" '{apiVersion: "v1", kind: "List", items: map(
            if .kind != "DaemonSet" then . else
                .spec.template.spec.containers[0] |= (
                    .image = $image
                    | .imagePullPolicy = "Never"
                    | .args = ["--cloud-provider=external-cloudstack", "--cloud-config=/config/cloud-config",
                               "--leader-elect=\($leader_elect)", "--v=4"]
                    | .resources = {requests: {cpu: "100m", memory: "128Mi"}, limits: {cpu: "1", memory: "512Mi"}})
            end)}'
}
