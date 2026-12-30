log_level = ""
plugin "docker" {
  config { allow_privileged = false }
}
server {
  enabled = true
  raft_multiplier = 0
}
