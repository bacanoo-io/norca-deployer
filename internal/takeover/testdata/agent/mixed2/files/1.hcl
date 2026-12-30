# testdata/gen/main.go writes this file.
name = "2h"
plugin_dir = "2h"
log_level = ""
log_json = false
log_include_location = true
log_rotate_duration = ""
log_rotate_bytes = 6
ports {
rpc = 0
bus_leafnode = 6
}
addresses {
}
advertise {
}
acl {
role_ttl = "1h"
}
telemetry {
prometheus {
enabled = true
}
otlp {
retry {
initial_interval = "1h"
max_interval = "1h"
}
}
use_node_name = false
publish_node_metrics = true
disable_dispatched_job_summary_metrics = false
}
leave_on_terminate = false
consul {
server_serf_check_name = "1h"
server_rpc_check_name = "1h"
tags = ["1h"]
auto_advertise = true
address = "1h"
grpc_address = "2h"
allow_unauthenticated = false
ssl = true
verify_ssl = false
grpc_ca_file = "1h"
key_file = ""
server_auto_join = true
}
vault {
enabled = false
address = "2h"
cert_file = "1h"
tls_skip_verify = true
}
ui {
enabled = true
content_security_policy {
img_src = ["1h"]
script_src = ["2h"]
}
consul {
}
vault {
}
}
http_api_response_headers {
 b = "2h"
}
sentinel {
}
plugin "two" {
args = ["1h"]
config {
 b = "2h"
}
}
limits {
https_handshake_timeout = ""
http_max_conns_per_client = 5
rpc_handshake_timeout = "2h"
rpc_max_conns_per_client = 5
token_read_requests_per_second = 6
token_write_burst = 6
exec_max_frame_bytes = 0
parse_max_memory = "1h"
parse_max_time = "2h"
parse_max_concurrent = 6
}
