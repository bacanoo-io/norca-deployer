# Checked by the servers on every job of the namespace apps. In a module the
# match and the rules are attributes (as workbook import writes them).
admission "apps-baseline" {
  description = "Baseline rules for the jobs of the apps namespace"
  action      = "warn" # report the violations; "deny" rejects the job

  match = {
    namespaces = ["apps"]
  }

  rules = [{
    expression = "job.TaskGroups.all(g, g.Count <= 10)"
    message    = "A task group of the apps namespace may have at most 10 instances."
  }]
}
