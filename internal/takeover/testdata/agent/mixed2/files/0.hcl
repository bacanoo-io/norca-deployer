# testdata/gen/main.go writes this file.
region = "1h"
datacenter = "1h"
data_dir = "1h"
plugin_dir = "2h"
log_file = "1h"
log_rotate_bytes = 0
log_rotate_max_files = 0
enable_debug = true
ports {
http = 6
rpc = 6
serf = 0
bus = 6
bus_leafnode = 0
}
addresses {
rpc = "1h"
}
advertise {
http = "2h"
rpc = "1h"
}
server {
auto_revert_bound_policies = "2h"
data_dir = "1h"
raft_multiplier = 0
num_schedulers = 0
job_gc_threshold = "2h"
eval_gc_threshold = ""
batch_eval_gc_threshold = "2h"
csi_volume_claim_gc_threshold = "2h"
acl_token_gc_threshold = "2h"
root_key_gc_interval = ""
root_key_gc_threshold = "1h"
root_key_rotation_threshold = ""
heartbeat_grace = "1h"
min_heartbeat_ttl = "2h"
max_heartbeats_per_second = 5
role = "2h"
upgrade_version = ""
server_join {
start_join = ["1h"]
retry_join = ["1h"]
retry_max = 5
retry_interval = "1h"
}
default_scheduler_config {
preemption_config {
sysbatch_scheduler_enabled = false
service_scheduler_enabled = false
}
pause_eval_broker = false
}
plan_rejection_tracker {
enabled = true
node_threshold = 6
}
license_path = "1h"
deploy_query_rate_limit = 6
badger {
profile = "2h"
mem_table_size_mb = 5
block_cache_size_mb = 6
value_log_gc_interval = "1h"
value_threshold_kb = 0
value_log_file_size_mb = 6
compression = ""
}
raft_boltdb {
no_freelist_sync = false
}
raft_snapshot_threshold = 6
raft_trailing_logs = 5
autoscaler {
enabled = false
min_cooldown = ""
default_evaluation_interval = ""
default_cooldown = "2h"
plugin_dir = "2h"
rate_limit = 0
rate_limit_burst = 0
settle_timeout = ""
hold_warn = "1h"
metrics_window = ""
client_metrics_interval = "2h"
apm "two" {
namespaces = ["2h"]
}
strategy "two" {
driver = ""
args = ["2h"]
config {
 b = "2h"
}
namespaces = []
}
}
bus {
enabled = false
max_memory = "2h"
max_storage = ""
max_payload = "1h"
consul_kv_max_bytes = ""
rigger_logs_max_bytes = "1h"
rigger_logs_max_age = "1h"
rigger_bundles_max_bytes = "2h"
max_connections = 6
reader_compact_threshold = 5
leafnodes {
}
}
metrics_store {
enabled = false
retention = ""
sample_interval = ""
max_series = 0
wal_buffered_size = 6
}
rebalancer {
dry_run = true
interval = "1h"
drain_timeout = "1h"
node_pools = ["1h"]
cancel_on_blocked_evals = false
scope = "1h"
trigger = "2h"
}
rigger {
fetch_tree_max_bytes = "2h"
fetch_file_max_bytes = ""
fetch_tree_max_files = 6
fetch_mirror_max_bytes = ""
evaluation_max_steps = 0
evaluation_max_time = "1h"
}
secrets {
audit_rotate_max_files = 6
operator_max_concurrent = 5
operator_timeout = "1h"
}
admission {
webhook "one" {
timeout = "2h"
failure_policy = "2h"
namespaces = []
exclude_namespaces = ["1h"]
cert_file = "2h"
}
}
mtls {
leaf_cert_ttl = ""
ca_cert_ttl = ""
}
keyring {
seal "one" {
threshold = 5
}
}
native_service_discovery {
default_overflow_fraction = 0
}
}
acl {
enabled = true
token_ttl = "2h"
policy_ttl = ""
token_min_expiration_ttl = "2h"
token_max_expiration_ttl = "1h"
}
leave_on_terminate = false
syslog_facility = "2h"
disable_update_check = false
disable_anonymous_signature = true
consul {
server_service_name = "2h"
server_http_check_name = "1h"
server_serf_check_name = ""
server_rpc_check_name = "1h"
client_service_name = "2h"
tags = ["1h"]
checks_use_advertise = false
allow_unauthenticated = false
auth = "1h"
ssl = false
grpc_ca_file = "2h"
server_auto_join = false
client_auto_join = false
namespace = ""
}
vault {
token = "2h"
task_token_ttl = "1h"
ca_path = "1h"
cert_file = "1h"
key_file = ""
tls_skip_verify = false
}
http_api_response_headers {
 a = "1h"
}
sentinel {
}
autopilot {
last_contact_threshold = "2h"
min_quorum = 0
enable_custom_upgrades = false
target_voters = 5
standby_failover_after = "1h"
standby_cooldown = "2h"
}
plugin "two" {
args = []
config {
 b = "2h"
}
}
