# The allocations of the api take connections only on their HTTP port, in
# the format of norca network-policy apply. The selector matches the meta
# of the job and of its group; the namespace is the directory's.
network_policy "api-ingress" {
  description = "Connections to the api only on its HTTP port"

  selector {
    app = "api"
  }

  ingress {
    from {
      cidr = ["10.0.0.0/8"]
    }

    ports = ["8080/tcp"]
  }
}
