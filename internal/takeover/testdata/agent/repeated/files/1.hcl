# A key that is there several times in a block of which only the plugin knows the keys.
plugin "podman" {
  config {
    socket { name = "a" }
    socket {
      name = "b"
      uri  = "unix:///b"
    }
    one { deep { a = 1 } }
    one { deep { a = 2 } }
    text = "x"
    text = "y"
    kept = true
    inner {
      t = 1
      t = 2
      b { c = 1 }
      b { c = 2 }
    }
    list = [1, 2]
    list = [3]
    objects = [{ a = 1 }]
    objects = [{ a = 2 }]
  }
  config {
    socket { name = "c" }
    kept = false
    more = 1
  }
}
server {
  autoscaler {
    apm "p" {
      driver = "prometheus"
      config {
        headers { A = "b" }
        headers { C = "d" }
      }
    }
    strategy "s" {
      config { step { a = 1 } }
      config { step { b = 2 } }
    }
  }
}
