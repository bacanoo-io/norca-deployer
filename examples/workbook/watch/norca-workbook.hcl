# The startup configuration of workbook watch: how the watcher reaches the
# cluster and the one workbook binding it runs. It lives outside the workbook, so a
# commit can never widen what the watcher may do.
region "global" {
  address   = "https://127.0.0.1:4646"
  ca_cert   = "/secrets/norca-ca.pem"
  token_env = "NORCA_TOKEN" # the workload identity of the watcher's job
}

values {
  env = ["APP_*"]
}

limits {
  max_changes = 20
  prune       = false # the watcher never prunes
}

watch {
  listen        = ":9096"
  api_token_env = "NORCA_WORKBOOK_API_TOKEN"
  debounce      = "10s"

  # The watcher's own job: never applied, healed or pruned by the watcher.
  # Running as a Norca job, it would also find it in its task environment.
  self {
    namespace = "platform"
    job       = "norca-platform"
  }

  binding "platform" {
    forgejo {
      url         = "https://git.example.com/acme/platform.git"
      branch      = "main"
      subpath     = "cluster-config"
      auth_secret = "!file:/secrets/git-token"
    }

    verify {
      public_keys = ["!file:/secrets/ops.asc"]
    }

    webhook {
      secret_key      = "!file:/secrets/webhook-secret"
      filter_branches = ["main"]
    }

    policy {
      mode          = "plan-only" # raise to apply once the plans look right
      poll_interval = "60s"
      auto_apply    = ["job", "data", "external-service", "custom-object"]
      heal          = ["admission-policy"]
      max_failures  = 3
    }
  }

  notification "ops" {
    url    = "!file:/secrets/chat-webhook"
    format = "slack"
    events = ["failed", "degraded", "drifted"]
  }
}
