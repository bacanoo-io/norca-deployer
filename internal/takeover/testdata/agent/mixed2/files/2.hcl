# testdata/gen/main.go writes this file.
region = "1h"
datacenter = ""
log_level = "2h"
log_json = true
log_rotate_duration = "1h"
log_rotate_max_files = 0
enable_debug = false
advertise {
}
client {
state_dir = "2h"
alloc_dir = "2h"
servers = ["2h"]
node_class = ""
options {
 b = "2h"
}
chroot_env {}
network_interface = ""
cpu_total_compute = 0
disk_free_mb = 5
reservable_cores = "1h"
max_kill_timeout = "2h"
dynamic_user_max = 6
state_store = ""
badger {
profile = "2h"
mem_table_size_mb = 5
value_log_gc_interval = "2h"
value_threshold_kb = 5
}
client_max_port = 0
reserved {
disk = 6
}
gc_inode_usage_threshold = 5
auto_resync = false
template {
function_denylist = []
disable_file_sandbox = false
max_stale = "1h"
wait {
min = "1h"
max = "2h"
}
wait_bounds {
min = ""
max = "1h"
}
vault_retry {
attempts = 6
max_backoff = "1h"
}
nomad_retry {
backoff = ""
max_backoff = "2h"
}
}
server_join {
retry_join = []
retry_interval = "1h"
}
host_volume "one" {
}
bridge_network_name = "1h"
cgroup_parent = "1h"
nomad_service_discovery = false
native_service_discovery {
default_healthy_only = false
}
consul_compat {
enabled = true
bind = "2h"
datacenter_from = ""
anonymous_token = ""
kv {
path = ""
nats {
urls = ["1h"]
bucket = "2h"
create_bucket = false
replicas = 6
password = "1h"
token = "2h"
cert_file = "2h"
key_file = "2h"
}
}
}
secrets {
route "one" {
provider = "2h"
}
route "two" {
provider = "1h"
}
vault_kv "one" {
path = "1h"
}
vault_compat {
enabled = false
bridge = false
token_ttl = ""
rate_burst = 0
}
}
artifact {
hg_timeout = "2h"
s3_timeout = "1h"
}
drain_on_shutdown {
ignore_system_jobs = false
force = true
}
alloc_migrate {
mode = ""
port = 5
}
}
server {
enabled = false
auto_revert_bound_policies = ""
raft_multiplier = 5
worker_shutdown_timeout = "1h"
node_gc_threshold = "2h"
eval_gc_threshold = "1h"
deployment_gc_threshold = ""
csi_plugin_gc_threshold = "2h"
root_key_gc_threshold = ""
root_key_rotation_threshold = "1h"
heartbeat_grace = ""
retry_join = []
retry_interval = "1h"
redundancy_zone = "1h"
upgrade_version = "2h"
encrypt = "2h"
server_join {
retry_max = 0
}
default_scheduler_config {
scheduler_algorithm = "2h"
preemption_config {
system_scheduler_enabled = false
batch_scheduler_enabled = true
service_scheduler_enabled = false
}
memory_oversubscription_enabled = false
}
enable_event_broker = false
event_buffer_size = 6
license_path = "2h"
search {
limit_query = 5
limit_results = 0
min_term_length = 5
}
badger {
num_level_zero_tables = 6
value_log_gc_interval = "2h"
}
raft_boltdb {
no_freelist_sync = false
}
raft_snapshot_threshold = 5
raft_trailing_logs = 6
job_max_priority = 6
job_max_source_size = ""
backup {
interval = "1h"
schedule = ""
timeout = ""
upload_concurrency = 6
include_keyring = true
browse_cache_ttl = "2h"
approval_ttl = "2h"
destination "one" {
path = "1h"
bucket = "2h"
force_path_style = false
access_key = "2h"
secret_key = "2h"
credentials_file = "2h"
profile = "1h"
prune = false
}
destination "two" {
type = "2h"
path = "1h"
endpoint = "1h"
region = "1h"
access_key = ""
secret_key = ""
kms_key = "1h"
encryption {
mode = "1h"
}
prune = false
}
encryption {
mode = "2h"
kms_key = "2h"
}
retention {
keep_monthly = 0
keep_failed = 5
}
signing {
trusted_keys = ["1h"]
}
}
bus {
enabled = true
max_memory = "2h"
rigger_logs_max_bytes = "1h"
rigger_bundles_max_bytes = "1h"
max_connections = 5
leafnodes {
}
}
rebalancer {
dry_run = true
max_candidate_utilization = 5
max_score_loss = 6
node_cooldown = "1h"
node_pools = ["2h"]
after_drain = "1h"
scope = "1h"
trigger = "1h"
}
rigger {
fetch_file_max_bytes = "1h"
fetch_tree_max_files = 6
fetch_mirror_max_bytes = "2h"
evaluation_max_time = "1h"
}
secrets {
audit_rotate_duration = "2h"
audit_rotate_max_files = 5
expiry_warning = "2h"
operator_max_concurrent = 0
}
mtls {
enabled = false
leaf_cert_ttl = "1h"
ca_cert_ttl = "2h"
ca_activation_delay = "1h"
}
keyring {
seal "one" {
threshold = 5
}
}
native_service_discovery {
}
}
acl {
enabled = false
token_ttl = "1h"
token_min_expiration_ttl = "2h"
}
telemetry {
otlp {
retry {
enabled = false
max_interval = "2h"
max_elapsed = ""
}
resource_attributes {}
metrics {
temporality = "1h"
histograms = "1h"
}
traces {
enabled = true
trust_http_parent = true
max_queue_size = 5
}
}
disable_hostname = true
collection_interval = ""
publish_allocation_metrics = false
publish_node_metrics = true
}
enable_syslog = true
syslog_facility = ""
vault {
enabled = false
allow_unauthenticated = false
task_token_ttl = "1h"
address = ""
ca_file = "1h"
tls_skip_verify = true
}
ui {
enabled = false
content_security_policy {
default_src = []
form_action = ["2h"]
frame_ancestors = []
}
consul {
}
vault {
ui_url = "1h"
}
}
tls {
rpc = true
verify_server_hostname = true
ca_file = "1h"
}
http_api_response_headers {}
autopilot {
server_stabilization_time = ""
last_contact_threshold = "2h"
max_trailing_logs = 6
min_quorum = 0
enable_redundancy_zones = false
disable_upgrade_migration = false
enable_custom_upgrades = false
standby_failover_after = "1h"
standby_cooldown = ""
}
limits {
http_max_conns_per_client = 6
rpc_handshake_timeout = "2h"
token_read_requests_per_second = 5
exec_max_frame_bytes = 6
parse_max_memory = ""
parse_max_time = ""
parse_max_request_size = ""
}
