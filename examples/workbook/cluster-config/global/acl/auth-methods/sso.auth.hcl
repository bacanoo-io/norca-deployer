# Single sign-on through an OIDC provider. The client secret is not in the
# workbook: the deployer reads it from the environment variable
# APP_OIDC_CLIENT_SECRET (values.env of norca-workbook.hcl allows APP_*)
# and sends it as a sensitive value. The servers apply it and never store
# it in a release: it is in no plan, revision or answer.
auth_method "sso" {
  type           = "OIDC"
  token_locality = "global"
  max_token_ttl  = "8h"
  default        = true

  config {
    oidc_discovery_url    = "https://sso.example.com"
    oidc_client_id        = "norca"
    oidc_client_secret    = "!env:APP_OIDC_CLIENT_SECRET"
    bound_audiences       = ["norca"]
    allowed_redirect_uris = ["https://norca.example.com/ui/settings/tokens"]
    list_claim_mappings = {
      groups = "groups"
    }
  }
}
