# testdata/gen/main.go writes this file.
datacenter = "1h"
name = ""
data_dir = "2h"
log_json = false
log_file = ""
log_include_location = false
log_rotate_duration = ""
log_rotate_max_files = 0
bind_addr = "1h"
enable_debug = false
ports {
rpc = 0
serf = 0
bus = 5
}
addresses {
serf = ""
}
advertise {
http = "1h"
}
client {
enabled = true
state_dir = ""
servers = ["1h"]
network_speed = 6
cpu_total_compute = 0
memory_total_mb = 6
disk_free_mb = 5
dynamic_user_max = 5
state_store = "1h"
badger {
mem_table_size_mb = 6
num_level_zero_tables = 6
num_level_zero_tables_stall = 6
block_cache_size_mb = 0
value_log_file_size_mb = 0
}
max_dynamic_port = 0
gc_parallel_destroys = 6
gc_inode_usage_threshold = 0
gc_max_allocs = 5
auto_resync = false
disable_remote_exec = true
template {
function_blacklist = ["2h"]
max_stale = "1h"
block_query_wait = ""
wait {
min = ""
max = "1h"
}
wait_bounds {
min = ""
max = "1h"
}
consul_retry {
attempts = 0
}
vault_retry {
backoff = ""
}
nomad_retry {
attempts = 5
backoff = ""
}
}
cni_path = ""
cni_config_dir = "1h"
bridge_network_name = "1h"
bridge_network_subnet = "1h"
bridge_network_hairpin_mode = false
host_network "one" {
cidr = "1h"
reserved_ports = "2h"
}
bind_wildcard_default_host_network = false
cgroup_parent = "2h"
nomad_service_discovery = false
native_service_discovery {
default_healthy_only = true
}
consul_compat {
datacenter_from = "1h"
anonymous_token = ""
}
bus {
}
usage {
enabled = false
app_metrics = true
}
secrets {
route "one" {
provider = "2h"
}
vault_compat {
bridge = true
rate_limit = 0
rate_burst = 5
}
}
drain_on_shutdown {
}
}
server {
auto_revert_bound_policies = ""
bootstrap_expect = 0
protocol_version = 5
raft_multiplier = 6
enabled_schedulers = []
worker_shutdown_timeout = "1h"
node_gc_threshold = "1h"
csi_volume_claim_gc_interval = "1h"
acl_token_gc_threshold = "2h"
root_key_gc_interval = "1h"
min_heartbeat_ttl = "1h"
max_heartbeats_per_second = 6
failover_heartbeat_ttl = ""
start_join = ["1h"]
retry_join = ["1h"]
retry_interval = "2h"
upgrade_version = "1h"
encrypt = "2h"
server_join {
retry_max = 5
retry_interval = "2h"
}
default_scheduler_config {
scheduler_algorithm = "1h"
preemption_config {
service_scheduler_enabled = true
}
memory_oversubscription_enabled = true
}
plan_rejection_tracker {
enabled = false
}
license_path = ""
search {
limit_query = 5
limit_results = 0
}
deploy_query_rate_limit = 5
raft_store = "1h"
badger {
profile = ""
mem_table_size_mb = 0
num_level_zero_tables = 0
num_level_zero_tables_stall = 6
num_compactors = 6
block_cache_size_mb = 6
index_cache_size_mb = 5
value_log_gc_interval = "1h"
value_threshold_kb = 0
compression = "2h"
}
raft_boltdb {
}
raft_snapshot_threshold = 0
job_max_priority = 5
job_tracked_versions = 5
autoscaler {
enabled = false
min_cooldown = "2h"
default_evaluation_interval = ""
plugin_dir = "1h"
rate_limit_burst = 5
settle_timeout = "1h"
hold_warn = "1h"
client_metrics_interval = "2h"
strategy "one" {
driver = ""
config {
 a = "1h"
}
}
strategy "two" {
args = ["2h"]
namespaces = ["1h"]
}
}
backup {
enabled = false
interval = "1h"
retry_interval = "2h"
part_size = "1h"
upload_concurrency = 6
verify_checksum = false
browse_cache_ttl = ""
require_approval = true
destination "two" {
type = "1h"
endpoint = ""
bucket = "2h"
access_key = ""
secret_key = ""
credentials_file = "2h"
ca_file = ""
sse = "2h"
encryption {
mode = "1h"
kms_key = "2h"
}
}
encryption {
recipients = ["2h"]
kms_key = ""
}
retention {
keep_hourly = 6
min_keep = 0
keep_failed = 0
}
signing {
trusted_keys = ["1h"]
}
}
bus {
enabled = false
max_memory = "1h"
consul_kv_max_bytes = "2h"
rigger_logs_max_bytes = "1h"
rigger_logs_max_age = ""
rigger_bundles_max_bytes = "2h"
reader_compact_threshold = 0
events {
subject_prefix = "2h"
max_age = "2h"
max_consumers = 5
}
leafnodes {
enabled = false
}
}
rigger {
fetch_tree_max_bytes = "2h"
evaluation_max_steps = 5
evaluation_max_time = "2h"
}
admission {
webhook "two" {
url = ""
mode = "1h"
timeout = ""
namespaces = ["2h"]
variable_paths = ["2h"]
cert_file = ""
}
}
keyring {
seal "two" {
threshold = 6
}
}
native_service_discovery {
}
}
telemetry {
prometheus {
expiration = "2h"
}
otlp {
compression = ""
retry {
enabled = true
max_interval = "2h"
}
metrics {
enabled = true
histograms = "2h"
}
logs {
enabled = true
}
}
disable_hostname = true
collection_interval = "2h"
publish_allocation_metrics = false
disable_rpc_rate_metrics_labels = true
}
consul {
server_service_name = "2h"
server_http_check_name = "1h"
server_serf_check_name = "1h"
client_service_name = "1h"
client_http_check_name = "2h"
auto_advertise = false
token = "2h"
allow_unauthenticated = false
auth = ""
ssl = false
verify_ssl = false
grpc_ca_file = ""
ca_file = "1h"
cert_file = ""
key_file = ""
server_auto_join = false
namespace = "1h"
}
vault {
enabled = false
token = "2h"
create_from_role = ""
allow_unauthenticated = false
address = "1h"
ca_file = ""
ca_path = "1h"
cert_file = "2h"
key_file = ""
}
ui {
enabled = false
content_security_policy {
connect_src = []
frame_ancestors = ["1h"]
style_src = ["2h"]
}
consul {
ui_url = "2h"
}
label {
}
}
tls {
http = false
rpc = false
verify_server_hostname = false
ca_file = ""
cert_file = ""
key_file = "1h"
rpc_upgrade_mode = true
verify_https_client = true
tls_cipher_suites = ""
tls_min_version = ""
}
http_api_response_headers {}
sentinel {
}
autopilot {
cleanup_dead_servers = true
server_stabilization_time = "1h"
last_contact_threshold = ""
max_trailing_logs = 6
min_quorum = 5
enable_redundancy_zones = true
disable_upgrade_migration = false
standby_failover_after = "2h"
}
plugin "one" {
args = []
config {
 a = "1h"
}
}
