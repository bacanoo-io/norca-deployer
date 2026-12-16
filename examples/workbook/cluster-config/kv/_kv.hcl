# The keys of the built-in Consul KV the workbook manages (the stack
# workbook-cluster): the key space of the clients' kv block, and the prefixes.
namespace = "default"
path      = "consul/kv"

prefix "app/" {
  mode = "sync"
}

prefix "feature/" {
  mode = "create-only"
}

entry "feature/dark-mode" {
  value = "false"
}
