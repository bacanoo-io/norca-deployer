# An object of the kind of global/object-kinds/: tree-global, applied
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
