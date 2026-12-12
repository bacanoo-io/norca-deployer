# The configuration package of the federation: a Rigger stack that renders
# configuration only (a namespace and an ACL policy), no job and no secret.
# Each region installs it with its own values, regions/<region>.vars.hcl.

rigger {
  name      = "federation-config"
  namespace = "default"
}

module "team" {
  source = "./modules/team"

  values = {
    description = var.team_description
    read_only   = var.team_read_only
  }
}
