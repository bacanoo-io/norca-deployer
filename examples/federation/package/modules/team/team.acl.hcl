policy "team" {
  name        = "team"
  description = "The members of the namespace team"

  rules {
    namespace "team" {
      capabilities = var.read_only ? ["read-job", "read-logs"] : ["read-job", "read-logs", "submit-job"]
    }
  }
}
