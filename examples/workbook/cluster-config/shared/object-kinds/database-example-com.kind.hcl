# A kind of custom objects: databases the team asks for. The label is the
# file name; name is the kind itself.
kind "database-example-com" {
  name        = "Database"
  group       = "example.com"
  description = "A database a team asks for"
  namespaced  = true
  schema      = <<-JSON
    {
      "type": "object",
      "properties": {
        "spec": {
          "type": "object",
          "properties": {
            "engine": {"type": "string", "enum": ["postgres", "mysql"]},
            "size_gb": {"type": "integer", "minimum": 1}
          },
          "required": ["engine"]
        }
      }
    }
  JSON

  rule {
    expression = "self.spec.size_gb <= 100"
    message    = "A database is at most 100 GB."
  }

  columns {
    column "Engine" {
      path = "spec.engine"
    }
  }
}
