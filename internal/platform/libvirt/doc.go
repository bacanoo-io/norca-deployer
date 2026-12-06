// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package libvirt prepares a node as a VM host: the per-family table of the
// packages, repositories, units and configuration files of libvirt with
// QEMU/KVM, and the shipped defaults of the keys the deployer manages.
//
// The package holds no Ceph library: the RBD options name only the libvirt
// storage driver and the QEMU block driver, never librbd, ceph-common or any
// Ceph development package.
package libvirt
