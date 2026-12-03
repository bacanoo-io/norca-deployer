# The autopilot configuration of the region, in part. It also holds the
# standby settings (target_voters, standby_failover_after): a change of them
# changes how the servers fail over.
autopilot_config {
  cleanup_dead_servers   = true
  last_contact_threshold = "500ms"
}
