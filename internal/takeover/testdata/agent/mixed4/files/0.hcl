# testdata/gen/main.go writes this file.
datacenter = "2h"
plugin_dir = ""
log_level = "2h"
log_include_location = true
bind_addr = "1h"
ports {
http = 0
rpc = 5
bus = 5
bus_cluster = 6
bus_leafnode = 0
}
addresses {
http = ""
}
advertise {
http = "1h"
rpc = "1h"
serf = "2h"
}
server {
bootstrap_expect = 0
protocol_version = 0
enabled_schedulers = []
worker_shutdown_timeout = ""
job_gc_threshold = ""
eval_gc_threshold = "2h"
csi_volume_claim_gc_threshold = "2h"
csi_plugin_gc_threshold = ""
root_key_gc_threshold = ""
root_key_rotation_threshold = "2h"
failover_heartbeat_ttl = ""
retry_join = []
retry_max = 5
retry_interval = "2h"
rejoin_after_leave = true
upgrade_version = ""
encrypt = "1h"
default_scheduler_config {
reject_job_registration = true
pause_eval_broker = true
}
plan_rejection_tracker {
enabled = false
node_window = "1h"
}
license_path = "2h"
deploy_query_rate_limit = 0
raft_boltdb {
no_freelist_sync = false
}
raft_snapshot_threshold = 5
raft_snapshot_interval = "2h"
job_default_priority = 0
backup {
enabled = false
retry_interval = ""
part_size = "1h"
include_keyring = false
browse_cache_ttl = "2h"
destination "one" {
type = ""
bucket = ""
access_key = "1h"
secret_key = "2h"
session_token = "2h"
credentials_file = ""
profile = "2h"
sse = "1h"
encryption {
}
}
destination "two" {
type = "2h"
path = ""
endpoint = "1h"
bucket = ""
region = "2h"
access_key = "2h"
secret_key = "2h"
profile = ""
ca_file = "2h"
encryption {
mode = ""
}
}
encryption {
}
}
bus {
max_payload = "1h"
consul_kv_max_bytes = ""
reader_compact_threshold = 0
events {
enabled = false
subject_prefix = "2h"
max_age = "1h"
max_consumers = 6
}
leafnodes {
}
}
metrics_store {
enabled = false
retention = "1h"
host_retention = ""
partition_duration = "2h"
sample_interval = ""
wal_buffered_size = 0
}
rebalancer {
enabled = false
dry_run = true
interval = "1h"
max_concurrent_drains = 6
drain_timeout = ""
fragmentation_threshold = 5
min_improvement = 0
max_candidate_utilization = 6
node_pools = ["2h"]
min_pool_nodes = 6
trigger = ""
}
rigger {
fetch_tree_max_files = 6
fetch_mirror_max_bytes = ""
evaluation_max_steps = 5
evaluation_max_time = "1h"
}
secrets {
audit_file = "2h"
audit_rotate_duration = "1h"
}
mtls {
ca_cert_ttl = "2h"
ca_activation_delay = "2h"
}
keyring {
seal "one" {
shares = 0
}
}
native_service_discovery {
default_overflow_fraction = 0
}
}
acl {
role_ttl = "2h"
token_min_expiration_ttl = "1h"
}
telemetry {
disable_hostname = false
publish_node_metrics = true
prefix_filter = ["1h"]
}
leave_on_interrupt = false
leave_on_terminate = false
disable_update_check = false
disable_anonymous_signature = true
ui {
enabled = false
content_security_policy {
connect_src = ["1h"]
form_action = ["1h"]
img_src = []
script_src = ["2h"]
}
consul {
ui_url = "1h"
}
vault {
}
label {
text_color = "2h"
}
}
tls {
cert_file = ""
verify_https_client = true
tls_min_version = "1h"
}
http_api_response_headers {
 b = "2h"
}
sentinel {
}
autopilot {
cleanup_dead_servers = false
target_voters = 6
}
plugin "one" {
args = []
config {}
}
plugin "two" {
args = ["1h"]
config {
 a = "1h"
}
}
