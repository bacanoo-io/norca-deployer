# No workload of the namespace apps reaches the metadata service of the
# cloud, in the format of norca network-policy apply -admin. Admin policies
# are stored per region. A policy is enforced only on allocations with a
# network namespace of their own (bridge, cni/*): with the default
# enforcement "required" the scheduler places no task group of a selected
# namespace in host mode. Hence apps only: namespaces = ["*"] would stop
# every host-mode job of the cluster, the system jobs of default included.
admin_network_policy "no-metadata" {
  description = "No workload of apps reaches the metadata service"
  priority    = 10
  namespaces  = ["apps"]

  egress {
    name   = "metadata"
    action = "deny"

    to {
      cidr = ["169.254.169.254/32"]
    }
  }
}
