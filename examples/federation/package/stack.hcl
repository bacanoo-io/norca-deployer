# The configuration package of the federation: a Rigger stack that renders
# configuration only (a namespace and an ACL policy), no job and no secret.
# Each region installs it with its own values, regions/<region>.vars.hcl.
#
# The stack is the stack federation of the namespace norca-system: each
# region applies the package with a federation run, which runs only that
# stack, and norca-federation publish refuses another name or namespace.

rigger {
  name      = "federation"
  namespace = "norca-system"
}

module "team" {
  source = "./modules/team"

  values = {
    description = var.team_description
    read_only   = var.team_read_only
  }
}
