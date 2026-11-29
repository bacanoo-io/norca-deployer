# A service outside the cluster, registered in its catalog so that the jobs
# of apps find it by name.
external "billing" {
  service = {
    name    = "billing"
    address = "10.0.0.5"
    port    = 8443
    tags    = ["billing", "https"]
  }
}
