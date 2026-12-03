# The scheduler configuration of the region, in part: the workbook owns the
# fields set here, the others keep their values and are never compared.
# Removing the file leaves the values as they are.
scheduler_config {
  scheduler_algorithm = "spread"

  preemption_config {
    service_scheduler_enabled = true
  }
}
