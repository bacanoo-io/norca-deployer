# The service site of the namespace web may call the service api of this
# namespace through the mesh. An intention has no name in Norca: the release
# knows it by its namespace, source namespace, source and destination, so a
# change of one of them makes a new intention (the old one is deleted after
# it); the action and the description change in place.
intention "web-to-api" {
  description      = "The site calls the api"
  source_namespace = "web"
  source           = "site"
  destination      = "api"
  action           = "allow"
}
