# The resources the namespace apps may use in the region.
quota "apps-quota" {
  description = "The resources of the namespace apps"

  limits = [{
    region = "global"
    region_limit = {
      cpu       = 4000
      memory_mb = 4096
    }
  }]
}
