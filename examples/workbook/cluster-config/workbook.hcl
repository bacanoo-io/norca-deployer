# The manifest of the workbook: what the files mean. How the program reaches the
# cluster is in the startup configuration (../norca-workbook.hcl), outside the workbook.
workbook {
  name        = "example"
  version     = "norca.io/workbook/v1alpha1"
  environment = "dev"
}

# Applied right after workbook-cluster; the written stack web-settings follows.
stack_order = ["workbook-ns-apps"]
