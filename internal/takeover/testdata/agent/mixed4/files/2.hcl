# testdata/gen/main.go writes this file.
region = "1h"
datacenter = ""
log_level = "1h"
log_json = false
log_rotate_duration = "2h"
log_rotate_bytes = 6
log_rotate_max_files = 5
enable_debug = false
ports {
http = 6
bus = 0
bus_cluster = 5
bus_leafnode = 5
}
addresses {
http = "1h"
rpc = "1h"
serf = ""
}
advertise {
rpc = "2h"
serf = "1h"
}
server {
enabled = false
auto_revert_bound_policies = "1h"
bootstrap_expect = 0
data_dir = ""
protocol_version = 6
raft_multiplier = 5
worker_shutdown_timeout = ""
node_gc_threshold = "2h"
csi_plugin_gc_threshold = ""
root_key_gc_interval = ""
root_key_gc_threshold = "2h"
heartbeat_grace = "1h"
min_heartbeat_ttl = "1h"
start_join = []
retry_interval = "1h"
rejoin_after_leave = false
redundancy_zone = "2h"
upgrade_version = "1h"
server_join {
start_join = ["1h"]
retry_join = []
retry_max = 0
}
default_scheduler_config {
preemption_config {
}
}
plan_rejection_tracker {
}
enable_event_broker = true
search {
fuzzy_enabled = true
limit_results = 0
min_term_length = 5
}
deploy_query_rate_limit = 6
raft_store = "1h"
raft_boltdb {
no_freelist_sync = false
}
job_default_priority = 6
job_max_priority = 0
job_max_source_size = "2h"
backup {
enabled = false
interval = "2h"
jitter = "1h"
timeout = "1h"
include_keyring = false
verify_checksum = true
browse_cache_ttl = "2h"
approval_ttl = "1h"
destination "one" {
prefix = ""
force_path_style = false
secret_key = ""
session_token = ""
credentials_file = "2h"
ca_file = "2h"
sse = "1h"
kms_key = "2h"
prune = false
}
encryption {
mode = ""
}
retention {
keep_daily = 0
keep_monthly = 5
}
signing {
key_file = "2h"
trusted_keys = []
}
}
bus {
max_storage = ""
consul_kv_max_bytes = ""
rigger_logs_max_bytes = "2h"
rigger_bundles_max_bytes = ""
reader_compact_threshold = 6
events {
subject_prefix = "2h"
max_consumers = 5
}
leafnodes {
enabled = false
}
}
metrics_store {
enabled = true
retention = ""
host_retention = "2h"
partition_duration = "2h"
sample_interval = ""
max_disk_size = "2h"
host_max_disk_size = ""
max_series = 0
}
rebalancer {
dry_run = false
max_concurrent_drains = 6
drain_timeout = "1h"
fragmentation_threshold = 0
max_target_utilization = 6
node_cooldown = "2h"
node_pools = ["2h"]
cancel_on_blocked_evals = false
after_drain = ""
}
rigger {
fetch_tree_max_bytes = "2h"
}
secrets {
audit_rotate_duration = "2h"
audit_rotate_max_files = 6
operator_timeout = "1h"
}
admission {
}
mtls {
trust_domain = "2h"
leaf_cert_ttl = "1h"
ca_cert_ttl = "2h"
ca_activation_delay = "1h"
}
native_service_discovery {
default_overflow_fraction = 5
}
}
acl {
enabled = false
role_ttl = "2h"
token_min_expiration_ttl = "2h"
token_max_expiration_ttl = "1h"
}
enable_syslog = false
disable_update_check = false
disable_anonymous_signature = false
consul {
server_rpc_check_name = ""
checks_use_advertise = true
grpc_address = "1h"
timeout = "1h"
token = ""
auth = "2h"
ssl = false
share_ssl = false
verify_ssl = false
key_file = ""
server_auto_join = false
namespace = "1h"
}
vault {
create_from_role = "2h"
task_token_ttl = ""
ca_file = "2h"
cert_file = ""
key_file = "2h"
tls_skip_verify = true
tls_server_name = "1h"
}
ui {
enabled = false
content_security_policy {
connect_src = ["2h"]
default_src = []
frame_ancestors = ["2h"]
img_src = []
}
consul {
}
}
tls {
verify_server_hostname = true
ca_file = "1h"
distrusted_ca_file = "1h"
key_file = "2h"
verify_https_client = true
tls_min_version = ""
}
http_api_response_headers {}
autopilot {
last_contact_threshold = "2h"
enable_redundancy_zones = false
enable_custom_upgrades = false
standby_failover_after = ""
}
plugin "two" {
}
limits {
http_max_conns_per_client = 0
rpc_max_conns_per_client = 6
token_read_requests_per_second = 6
token_write_requests_per_second = 5
token_write_burst = 5
exec_max_frame_bytes = 6
parse_max_memory = "2h"
}
