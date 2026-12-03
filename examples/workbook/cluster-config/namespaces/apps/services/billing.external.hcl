# A service outside the cluster, registered in its catalog so that the jobs
# of apps find it by name; in the file format of norca service apply. The
# name of the service is the label.
external "billing" {
  address = "10.0.0.5"
  port    = 8443
  tags    = ["billing", "https"]
}
