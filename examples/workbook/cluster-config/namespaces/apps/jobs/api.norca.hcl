# The namespace comes from the path (namespaces/apps/): the job sets none.
job "api" {
  type        = "service"
  datacenters = ["*"]

  # The selector of the network policy api-ingress.
  meta {
    app = "api"
  }

  group "api" {
    count = 1

    task "api" {
      driver = "docker"

      config {
        image = "registry.internal/apps/api:1.4.2"
      }

      resources {
        cpu    = 100
        memory = 128
      }
    }
  }
}
