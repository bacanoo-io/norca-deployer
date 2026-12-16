# The resources the namespace apps may use in the region, in the file
# format of norca quota init.
quota "apps-quota" {
  description = "The resources of the namespace apps"

  limit {
    region = "global"

    region_limit {
      cpu    = 4000
      memory = 4096
    }
  }
}
