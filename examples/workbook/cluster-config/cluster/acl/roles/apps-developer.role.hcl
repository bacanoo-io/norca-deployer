# The role of the developers of the namespace apps: the policy
# apps-developer (../policies). A token that an auth method makes for a
# member of the group developers takes this role (../binding-rules).
role "apps-developer" {
  description = "Developers of the namespace apps"
  policies    = ["apps-developer"]
}
