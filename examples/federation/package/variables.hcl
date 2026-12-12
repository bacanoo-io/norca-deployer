# Every variable has a default: the package is checked once without the
# values of a region.
variable "team_description" {
  type    = string
  default = "The team of the federation"
}

variable "team_read_only" {
  type    = bool
  default = false
}
