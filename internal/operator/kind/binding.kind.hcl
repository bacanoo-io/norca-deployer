# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: Apache-2.0

# The Binding object kind: a GitOps binding run by norca-gitops, the GitOps
# controller of norca-deployer in the cluster. Register it (operator write is
# required) with:
#
#   norca object-kind apply binding.kind.hcl
#
# A Binding names the secrets of its credentials and tokens; they are paths of
# the secret store in its own namespace, below gitops/<name of the Binding>/ or
# gitops/shared/. The schema, the rule below and norca-gitops refuse every
# other path. A repository or notification secret is sent only to the URLs its
# allowed_urls item names.
kind "Binding" {
  group       = "gitops.norca.io"
  description = "A GitOps binding of a stack or a workbook, run by norca-gitops"
  namespaced  = true
  version     = 1
  schema      = file("binding.schema.json")

  rule {
    expression = "[has(self.spec.repository), has(self.spec.published), has(self.spec.federation)].filter(s, s).size() == 1"
    message    = "a Binding has exactly one source: repository, published or federation"
  }

  rule {
    expression = <<-CEL
      ([
        has(self.spec.repository) && has(self.spec.repository.auth_secret) ? self.spec.repository.auth_secret : '',
        has(self.spec.values_secret) ? self.spec.values_secret : '',
        has(self.spec.key_secret) ? self.spec.key_secret : '',
        has(self.spec.tokens) && has(self.spec.tokens.default) ? self.spec.tokens.default : '',
        has(self.spec.tokens) && has(self.spec.tokens.plan) ? self.spec.tokens.plan : '',
        has(self.spec.webhook) ? self.spec.webhook.secret : ''
      ]
      + (has(self.spec.tokens) && has(self.spec.tokens.scoped) ? self.spec.tokens.scoped.map(t, t.secret) : [])
      + (has(self.spec.notifications) ? self.spec.notifications.map(n, n.url_secret) : [])
      ).all(p, p == '' || (
        (p.startsWith('gitops/' + self.metadata.name + '/') || p.startsWith('gitops/shared/'))
        && !p.matches('(^|/)[.][.]?(/|$)') && !p.contains('//') && !p.endsWith('/')))
    CEL
    message = "a Binding names secrets below gitops/<its name>/ or gitops/shared/, without . and .. segments"
  }

  columns {
    column "Phase" { path = "status.phase" }
    column "Commit" { path = "status.lastAppliedCommit" }
    column "Last run" { path = "status.lastRun" }
    column "Failures" { path = "status.consecutiveFailures" }
  }
}
