# testdata/gen/main.go writes this file.
datacenter = "2h"
log_include_location = false
log_rotate_duration = "1h"
log_rotate_bytes = 6
addresses {
http = ""
rpc = "2h"
serf = "2h"
}
advertise {
rpc = "2h"
serf = ""
}
client {
enabled = false
meta {
 a = "1h"
}
chroot_env {
 b = "2h"
}
disk_total_mb = 5
disk_free_mb = 6
reservable_cores = "2h"
dynamic_user_min = 0
dynamic_user_max = 6
state_store = "2h"
badger {
profile = "1h"
mem_table_size_mb = 0
num_level_zero_tables_stall = 5
num_compactors = 5
block_cache_size_mb = 6
value_log_file_size_mb = 6
}
client_min_port = 6
max_dynamic_port = 5
min_dynamic_port = 6
reserved {
memory = 5
disk = 6
reserved_ports = "2h"
cores = "1h"
}
gc_interval = "2h"
gc_disk_usage_threshold = 5
gc_inode_usage_threshold = 5
gc_max_allocs = 6
disable_remote_exec = false
server_join {
start_join = ["1h"]
retry_join = ["2h"]
retry_max = 0
retry_interval = "2h"
}
host_volume "one" {
path = "2h"
read_only = false
}
bridge_network_subnet = "2h"
host_network "one" {
}
host_network "two" {
cidr = "1h"
interface = "2h"
}
native_service_discovery {
}
dns {
enabled = false
domain = ""
namespaces = []
}
consul_compat {
datacenter_from = ""
namespaces = []
}
bus {
enabled = false
}
secrets {
route "two" {
}
vault_compat {
bridge = true
token_ttl = "2h"
rate_limit = 5
rate_burst = 6
}
}
artifact {
gcs_timeout = ""
git_timeout = "2h"
hg_timeout = "2h"
s3_timeout = ""
decompression_file_count_limit = 0
disable_filesystem_isolation = false
set_environment_variables = ""
}
drain_on_shutdown {
deadline = "1h"
force = false
}
alloc_migrate {
mode = "2h"
}
}
server {
auto_revert_bound_policies = "2h"
bootstrap_expect = 6
data_dir = ""
raft_multiplier = 5
enabled_schedulers = []
job_gc_interval = ""
batch_eval_gc_threshold = "2h"
csi_volume_claim_gc_interval = "2h"
acl_token_gc_threshold = ""
root_key_gc_interval = "1h"
root_key_rotation_threshold = "1h"
object_tombstone_gc_threshold = "1h"
retry_max = 5
retry_interval = "1h"
rejoin_after_leave = false
role = ""
redundancy_zone = "2h"
upgrade_version = ""
encrypt = "2h"
server_join {
start_join = []
}
plan_rejection_tracker {
node_threshold = 0
}
license_path = "1h"
search {
fuzzy_enabled = false
}
deploy_query_rate_limit = 0
raft_boltdb {
}
raft_snapshot_threshold = 6
job_max_priority = 0
autoscaler {
min_cooldown = "1h"
default_cooldown = "1h"
hold_warn = "2h"
reported_ttl_max = "1h"
apm "one" {
args = ["2h"]
}
apm "two" {
args = []
namespaces = []
}
strategy "one" {
args = ["2h"]
config {}
}
node_scaling {
expander = ""
}
}
bus {
max_memory = ""
max_storage = "2h"
max_payload = "2h"
rigger_logs_max_bytes = ""
max_connections = 5
}
metrics_store {
partition_duration = ""
sample_interval = "1h"
max_disk_size = ""
max_series = 0
}
rebalancer {
drain_timeout = "2h"
min_improvement = 5
max_score_loss = 5
node_pools = ["1h"]
after_drain = ""
scope = ""
trigger = "2h"
}
rigger {
fetch_tree_max_files = 5
fetch_mirror_max_bytes = ""
evaluation_max_memory = ""
evaluation_max_time = ""
}
secrets {
audit_rotate_duration = "1h"
audit_rotate_max_files = 0
vault_fallback = true
expiry_warning = ""
}
admission {
}
mtls {
leaf_cert_ttl = "2h"
ca_cert_ttl = "1h"
}
keyring {
seal "one" {
threshold = 5
shares = 0
}
}
native_service_discovery {
}
}
telemetry {
prometheus {
enabled = true
expiration = ""
}
otlp {
timeout = ""
retry {
enabled = false
initial_interval = "1h"
max_interval = ""
}
traces {
enabled = true
trust_http_parent = false
max_export_batch = 6
}
logs {
enabled = false
events {
topics = []
}
}
}
collection_interval = "2h"
publish_node_metrics = false
filter_default = false
disable_dispatched_job_summary_metrics = false
}
leave_on_terminate = false
enable_syslog = false
consul {
server_rpc_check_name = "1h"
client_service_name = "1h"
checks_use_advertise = false
timeout = "1h"
token = "2h"
allow_unauthenticated = false
ssl = false
share_ssl = false
verify_ssl = true
ca_file = ""
key_file = "1h"
namespace = "1h"
}
vault {
token = "1h"
task_token_ttl = "1h"
ca_path = "1h"
tls_skip_verify = false
}
ui {
content_security_policy {
connect_src = ["1h"]
frame_ancestors = []
}
vault {
ui_url = "2h"
}
label {
text = "2h"
text_color = ""
}
}
tls {
rpc = false
cert_file = ""
tls_cipher_suites = ""
tls_min_version = "1h"
}
http_api_response_headers {
 b = "2h"
}
autopilot {
server_stabilization_time = "2h"
max_trailing_logs = 5
min_quorum = 0
standby_cooldown = "1h"
}
limits {
https_handshake_timeout = ""
http_max_conns_per_client = 6
rpc_max_conns_per_client = 6
token_write_requests_per_second = 0
token_write_burst = 6
parse_max_time = "2h"
parse_max_concurrent = 6
}
