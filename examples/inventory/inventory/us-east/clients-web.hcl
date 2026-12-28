clients {
  hostname = "us-east-web-1"
  host     = "10.1.0.21"
}

clients {
  hostname   = "us-east-web-2"
  host       = "10.1.0.22"
  datacenter = "us-east-b"             # Over the datacenter of the plan.
}
