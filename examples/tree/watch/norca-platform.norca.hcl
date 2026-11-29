# tree watch as a Norca job: the platform watches itself from inside. One
# instance; two would both apply. Its token is its workload identity
# (NORCA_TOKEN), with the policy of tree-watch.acl.hcl bound to it. The
# startup configuration and the files it names come from the Variable
# nomad/jobs/norca-platform, never from the job file.
job "norca-platform" {
  namespace   = "platform"
  datacenters = ["*"]
  type        = "service"

  group "watch" {
    count = 1

    network {
      port "http" {
        to = 9096
      }
    }

    service {
      name = "norca-platform"
      port = "http"

      check {
        type     = "http"
        path     = "/healthz"
        interval = "10s"
        timeout  = "2s"
      }
    }

    task "watch" {
      driver = "docker"

      config {
        image = "registry.example.com/norca-deployer:0.9"
        ports = ["http"]
        args  = ["tree", "watch", "--config", "/secrets/norca-tree.hcl"]
      }

      identity {
        env = true # NORCA_TOKEN: no static management token
      }

      env {
        NORCA_DEPLOYER_EXPERIMENTAL = "tree"
      }

      template {
        destination = "secrets/norca-tree.hcl"
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}{{ .config }}{{ end }}"
      }

      template {
        destination = "secrets/git-token"
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}{{ .git_token }}{{ end }}"
      }

      template {
        destination = "secrets/webhook-secret"
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}{{ .webhook_secret }}{{ end }}"
      }

      template {
        destination = "secrets/env"
        env         = true
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}NORCA_TREE_API_TOKEN={{ .api_token }}{{ end }}"
      }

      resources {
        cpu    = 200
        memory = 256
      }
    }
  }
}
