# Two blocks with one label in one file, and names and values in other forms.
Region = "eu"
SERVER {
  enabled          = "true"
  bootstrap_expect = "3"
}
client {
  options { "a" = 1, "b" = true, "c.d" = 0x10 }
  gc_disk_usage_threshold = 80
  meta = {
    "text" = <<TEXT
two
lines
TEXT
  }
  host_volume "data" { path = "/one" }
  host_volume "data" { read_only = true }
  host_network "public" { cidr = "10.0.0.0/8" }
  host_network "public" { cidr = "10.1.0.0/16" }
}
plugin "raw_exec" { config { enabled = true } }
plugin "raw_exec" { args = ["x"] }
