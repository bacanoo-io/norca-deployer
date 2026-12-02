# A member of the group developers who signs in through sso gets the role
# apps-developer. A binding rule has no name in Norca: the release knows it
# by its auth method, bind type, bind name and selector, so a change of one
# of them makes a new rule (the old one is deleted after it); the
# description changes in place.
binding_rule "apps-developers" {
  description = "Developers sign in with the role apps-developer"
  auth_method = "sso"
  selector    = "\"developers\" in list.groups"
  bind_type   = "role"
  bind_name   = "apps-developer"
}
