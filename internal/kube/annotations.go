// SPDX-License-Identifier: Apache-2.0

package kube

// UpgradeCordonAnnotation marks a node the Kubernetes upgrade cordoned, so only
// that cordon is lifted afterwards and an operator's own cordon stays.
const UpgradeCordonAnnotation = "solo-provisioner/cordoned-for-upgrade"
