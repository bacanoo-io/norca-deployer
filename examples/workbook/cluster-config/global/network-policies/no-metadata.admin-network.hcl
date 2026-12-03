# No workload of any namespace reaches the metadata service of the cloud,
# in the format of norca network-policy apply -admin. Admin policies are
# stored per region.
admin_network_policy "no-metadata" {
  description = "No workload reaches the metadata service"
  priority    = 10
  namespaces  = ["*"]

  egress {
    name   = "metadata"
    action = "deny"

    to {
      cidr = ["169.254.169.254/32"]
    }
  }
}
