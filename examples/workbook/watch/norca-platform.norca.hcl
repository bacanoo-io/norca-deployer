# workbook watch as a Norca job: the platform watches itself from inside. One
# instance; two would both apply. Its token is its workload identity
# (NORCA_TOKEN), with the policy of workbook-watch.acl.hcl bound to it. The
# startup configuration and every file it names (the CA of the cluster, the
# Git token, the public key of the signers, the webhook secret, the address
# of the chat webhook) come from the Variable nomad/jobs/norca-platform,
# never from the job file. Its items: config, ca_cert, git_token,
# signers_key, webhook_secret, chat_webhook, api_token.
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
        args  = ["workbook", "watch", "--config", "/secrets/norca-workbook.hcl"]
      }

      identity {
        env = true # NORCA_TOKEN: no static management token
      }

      template {
        destination = "secrets/norca-workbook.hcl"
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}{{ .config }}{{ end }}"
      }

      template {
        destination = "secrets/norca-ca.pem"
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}{{ .ca_cert }}{{ end }}"
      }

      template {
        destination = "secrets/git-token"
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}{{ .git_token }}{{ end }}"
      }

      template {
        destination = "secrets/ops.asc"
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}{{ .signers_key }}{{ end }}"
      }

      template {
        destination = "secrets/webhook-secret"
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}{{ .webhook_secret }}{{ end }}"
      }

      template {
        destination = "secrets/chat-webhook"
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}{{ .chat_webhook }}{{ end }}"
      }

      template {
        destination = "secrets/env"
        env         = true
        data        = "{{ with nomadVar \"nomad/jobs/norca-platform\" }}NORCA_WORKBOOK_API_TOKEN={{ .api_token }}{{ end }}"
      }

      resources {
        cpu    = 200
        memory = 256
      }
    }
  }
}
