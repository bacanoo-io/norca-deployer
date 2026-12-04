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

    # Bridge mode: the network policies of apps (api-ingress, the admin
    # policy no-metadata) are enforced only on allocations with a network
    # namespace of their own, and the scheduler places no task group they
    # select in host mode.
    network {
      mode = "bridge"

      port "http" {
        to = 8080
      }
    }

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
