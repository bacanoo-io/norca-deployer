# An object of the kind of shared/object-kinds/: workbook-shared, applied
# before this namespace, registers the kind.
object "orders-db" {
  kind = "example.com/Database"

  labels = {
    team = "apps"
  }

  spec = {
    engine  = "postgres"
    size_gb = 20
  }
}
