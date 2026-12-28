# What the nodes of every region have.

node {                                 # Servers and clients.
  connection {
    ssh_user     = "deploy"
    ssh_key_path = "~/.ssh/norca-deploy"
    become       = true
  }
}

clients {                              # Clients only.
  client_settings {
    drivers = ["docker", "exec"]
    reserved {
      cpu    = 500
      memory = 512
    }
  }
}
