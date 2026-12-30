# The policy of the watcher's job (bound to its workload identity by
# job_acl), for a binding whose auto_apply names jobs, Variables, external
# services and objects in the namespaces apps and web. It may write the
# releases there and what they hold; it may not write namespaces, quotas or
# ACL policies, so workbook-shared stays a manual workbook apply. Each plan of a
# stack reads its generated values, which are a secret: read-secret. A plan-only
# watcher needs only the read capabilities, and the status in the namespace default.
policy "workbook-watch" {
  name        = "workbook-watch"
  description = "workbook watch: the releases of the namespaces apps and web"

  rules {
    namespace "apps" {
      capabilities = ["read-job", "submit-job", "list-jobs", "read-secret"]

      object "rigger.norca.io/*" {
        capabilities = ["read", "write"]
      }

      variables {
        path "*" {
          capabilities = ["read", "write", "list"]
        }
      }
    }

    namespace "web" {
      capabilities = ["read-job", "submit-job", "list-jobs", "read-secret"]

      object "rigger.norca.io/*" {
        capabilities = ["read", "write"]
      }

      variables {
        path "*" {
          capabilities = ["read", "write", "list"]
        }
      }
    }

    # The binding status of the watcher: the Variable gitops/platform/status
    # of the namespace default (a workbook binding has no namespace of its own).
    namespace "default" {
      variables {
        path "gitops/*" {
          capabilities = ["read", "write", "list"]
        }
      }
    }

    # The version preflight.
    agent {
      policy = "read"
    }

    node {
      policy = "read"
    }
  }

  job_acl {
    namespace = "platform"
    job_id    = "norca-platform"
  }
}
