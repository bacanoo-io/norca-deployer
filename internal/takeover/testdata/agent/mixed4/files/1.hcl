# testdata/gen/main.go writes this file.
region = "2h"
name = ""
data_dir = "2h"
log_file = "1h"
log_rotate_bytes = 5
ports {
http = 0
rpc = 6
bus_cluster = 5
bus_leafnode = 0
}
addresses {
}
advertise {
http = "2h"
rpc = "1h"
}
client {
enabled = false
state_dir = "1h"
alloc_dir = ""
node_pool = ""
meta {
 a = "1h"
}
chroot_env {
 a = "1h"
}
network_speed = 6
cpu_total_compute = 0
reservable_cores = "1h"
dynamic_user_min = 0
client_min_port = 5
gc_disk_usage_threshold = 5
gc_inode_usage_threshold = 6
template {
function_blacklist = ["1h"]
max_stale = "1h"
wait {
min = "1h"
max = "2h"
}
vault_retry {
backoff = "2h"
max_backoff = "1h"
}
nomad_retry {
attempts = 6
backoff = "2h"
}
}
server_join {
start_join = []
retry_join = []
retry_max = 0
}
cni_path = "1h"
cni_config_dir = "1h"
bridge_network_subnet = ""
host_network "one" {
cidr = "2h"
reserved_ports = "1h"
}
host_network "two" {
cidr = "1h"
interface = "1h"
}
bind_wildcard_default_host_network = false
native_service_discovery {
}
dns {
bind = "1h"
domain = ""
ttl = "1h"
}
bus {
enabled = false
}
usage {
app_metrics = false
}
secrets {
route "one" {
}
vault_kv "one" {
kv_version = 5
path = "2h"
}
vault_compat {
enabled = false
bridge = false
}
}
artifact {
git_timeout = "2h"
decompression_file_count_limit = 6
decompression_size_limit = ""
}
drain_on_shutdown {
deadline = "2h"
force = false
}
alloc_migrate {
mode = "2h"
port = 6
}
}
server {
enabled = false
auto_revert_bound_policies = "2h"
data_dir = "1h"
protocol_version = 6
raft_multiplier = 6
num_schedulers = 5
worker_shutdown_timeout = ""
node_gc_threshold = ""
job_gc_threshold = ""
batch_eval_gc_threshold = ""
csi_volume_claim_gc_interval = ""
csi_volume_claim_gc_threshold = "2h"
acl_token_gc_threshold = ""
root_key_gc_threshold = ""
object_tombstone_gc_threshold = ""
heartbeat_grace = ""
min_heartbeat_ttl = "1h"
max_heartbeats_per_second = 5
start_join = ["2h"]
retry_max = 6
rejoin_after_leave = true
role = "2h"
redundancy_zone = "2h"
encrypt = "2h"
plan_rejection_tracker {
}
enable_event_broker = true
license_path = ""
search {
limit_query = 0
limit_results = 5
min_term_length = 0
}
raft_store = "1h"
badger {
profile = "1h"
num_level_zero_tables = 6
num_compactors = 0
index_cache_size_mb = 0
}
raft_boltdb {
no_freelist_sync = false
}
raft_snapshot_threshold = 0
job_tracked_versions = 5
autoscaler {
enabled = false
settle_timeout = "1h"
hold_warn = "2h"
metrics_window = ""
client_metrics_interval = ""
apm "two" {
args = []
namespaces = []
}
strategy "two" {
args = ["1h"]
namespaces = ["2h"]
}
}
backup {
enabled = false
interval = "1h"
jitter = "2h"
part_size = ""
upload_concurrency = 5
encryption {
mode = "2h"
}
retention {
keep_daily = 5
keep_weekly = 6
keep_monthly = 5
}
signing {
key_file = ""
}
}
bus {
enabled = false
max_memory = "1h"
rigger_logs_max_age = "2h"
rigger_bundles_max_bytes = "1h"
reader_compact_threshold = 5
events {
subject_prefix = "1h"
max_consumers = 5
}
leafnodes {
enabled = false
}
}
metrics_store {
host_retention = "1h"
max_series = 5
wal_buffered_size = 0
}
rebalancer {
enabled = false
interval = ""
max_concurrent_drains = 5
fragmentation_threshold = 5
min_improvement = 0
max_candidate_utilization = 5
max_target_utilization = 6
node_cooldown = "1h"
node_pools = ["2h"]
min_pool_nodes = 6
cancel_on_blocked_evals = true
after_drain = ""
scope = ""
trigger = "1h"
}
rigger {
fetch_tree_max_files = 0
fetch_mirror_max_bytes = ""
evaluation_max_memory = ""
evaluation_max_time = "2h"
}
secrets {
audit_rotate_max_files = 5
expiry_warning = "2h"
operator_max_concurrent = 5
}
mtls {
enabled = false
leaf_cert_ttl = "2h"
}
keyring {
}
native_service_discovery {
}
}
acl {
token_ttl = "2h"
policy_ttl = ""
}
telemetry {
prometheus {
enabled = true
}
otlp {
compression = "2h"
timeout = ""
retry {
enabled = false
}
resource_attributes {}
metrics {
histograms = ""
}
logs {
level = "1h"
events {
topics = ["2h"]
}
}
}
disable_hostname = true
publish_allocation_metrics = false
publish_node_metrics = false
prefix_filter = []
filter_default = false
disable_dispatched_job_summary_metrics = false
}
leave_on_interrupt = true
leave_on_terminate = true
disable_anonymous_signature = false
consul {
server_service_name = "2h"
client_service_name = "1h"
auto_advertise = true
address = "1h"
allow_unauthenticated = false
ssl = false
share_ssl = true
grpc_ca_file = ""
ca_file = "1h"
key_file = ""
server_auto_join = false
namespace = "2h"
}
vault {
enabled = false
token = "1h"
create_from_role = ""
allow_unauthenticated = false
task_token_ttl = "2h"
cert_file = "1h"
key_file = "1h"
tls_server_name = ""
}
http_api_response_headers {
 b = "2h"
}
sentinel {
}
plugin "two" {
}
limits {
token_read_requests_per_second = 0
token_write_requests_per_second = 6
exec_max_frame_bytes = 5
parse_max_memory = ""
parse_max_concurrent = 6
parse_max_request_size = ""
}
