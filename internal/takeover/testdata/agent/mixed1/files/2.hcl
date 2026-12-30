# testdata/gen/main.go writes this file.
region = ""
name = "1h"
data_dir = ""
plugin_dir = ""
log_level = "2h"
log_file = "1h"
log_rotate_bytes = 0
log_rotate_max_files = 5
ports {
http = 6
bus = 6
}
addresses {
rpc = "1h"
}
advertise {
}
client {
enabled = false
state_dir = "1h"
alloc_dir = "1h"
servers = []
node_class = "2h"
network_interface = "2h"
memory_total_mb = 6
disk_total_mb = 5
reservable_cores = ""
dynamic_user_min = 0
dynamic_user_max = 0
state_store = "1h"
badger {
profile = "2h"
num_memtables = 0
num_level_zero_tables_stall = 5
num_compactors = 0
block_cache_size_mb = 0
value_log_gc_interval = ""
value_threshold_kb = 5
value_log_file_size_mb = 0
compression = "2h"
}
client_max_port = 5
client_min_port = 5
max_dynamic_port = 0
gc_parallel_destroys = 0
gc_disk_usage_threshold = 6
gc_inode_usage_threshold = 0
no_host_uuid = true
auto_resync = false
disable_remote_exec = true
template {
function_denylist = ["1h"]
max_stale = "1h"
block_query_wait = ""
wait {
}
wait_bounds {
max = ""
}
consul_retry {
}
vault_retry {
attempts = 6
max_backoff = "2h"
}
}
server_join {
start_join = ["2h"]
retry_join = []
retry_interval = "1h"
}
host_volume "two" {
path = "1h"
read_only = false
}
cni_path = "1h"
cni_config_dir = "2h"
bridge_network_hairpin_mode = false
host_network "two" {
reserved_ports = "1h"
}
bind_wildcard_default_host_network = false
nomad_service_discovery = false
consul_compat {
datacenter_from = "2h"
anonymous_token = "2h"
}
bus {
enabled = false
}
usage {
enabled = false
app_metrics = false
}
secrets {
vault_kv "two" {
}
vault_compat {
enabled = false
bridge = true
rate_burst = 6
}
}
artifact {
http_read_timeout = "2h"
http_max_size = "1h"
gcs_timeout = ""
s3_timeout = ""
decompression_file_count_limit = 0
disable_filesystem_isolation = false
}
alloc_migrate {
port = 6
}
}
server {
auto_revert_bound_policies = "1h"
bootstrap_expect = 6
node_gc_threshold = "1h"
job_gc_interval = "2h"
job_gc_threshold = "1h"
deployment_gc_threshold = ""
csi_volume_claim_gc_interval = ""
acl_token_gc_threshold = "2h"
root_key_gc_interval = "2h"
object_tombstone_gc_threshold = ""
heartbeat_grace = "2h"
min_heartbeat_ttl = "1h"
max_heartbeats_per_second = 6
failover_heartbeat_ttl = ""
retry_join = []
retry_max = 6
rejoin_after_leave = false
redundancy_zone = "2h"
upgrade_version = "1h"
encrypt = ""
plan_rejection_tracker {
node_threshold = 5
node_window = "2h"
}
event_buffer_size = 6
badger {
mem_table_size_mb = 5
num_memtables = 6
num_level_zero_tables = 6
index_cache_size_mb = 0
value_log_gc_interval = ""
value_log_file_size_mb = 0
}
job_default_priority = 5
job_max_priority = 0
autoscaler {
default_engine = "1h"
min_eval_interval = ""
min_cooldown = ""
default_evaluation_interval = "1h"
eval_workers = 5
rate_limit = 0
settle_timeout = ""
hold_warn = "2h"
client_metrics_interval = "1h"
apm "two" {
config {
 b = "2h"
}
}
strategy "one" {
args = []
config {
 b = "2h"
}
}
}
backup {
enabled = true
interval = "1h"
schedule = "2h"
upload_concurrency = 5
verify_checksum = false
destination "one" {
type = "2h"
path = "1h"
endpoint = "2h"
prefix = "2h"
region = "1h"
force_path_style = false
session_token = "2h"
credentials_file = "2h"
ca_file = "2h"
kms_key = ""
encryption {
mode = "1h"
}
prune = false
}
encryption {
kms_key = ""
}
retention {
keep_hourly = 0
keep_daily = 0
keep_monthly = 5
keep_failed = 5
}
signing {
key_file = "1h"
}
}
bus {
enabled = false
max_memory = ""
max_storage = "2h"
max_payload = ""
events {
enabled = true
subject_prefix = "1h"
max_bytes = "2h"
}
leafnodes {
}
}
metrics_store {
enabled = true
}
rigger {
fetch_tree_max_files = 6
evaluation_max_memory = "1h"
}
secrets {
audit_file = "1h"
audit_rotate_bytes = 5
audit_rotate_duration = "1h"
audit_rotate_max_files = 6
operator_timeout = "2h"
}
mtls {
enabled = true
trust_domain = ""
ca_cert_ttl = "1h"
ca_activation_delay = ""
}
keyring {
}
native_service_discovery {
}
}
acl {
token_ttl = "1h"
policy_ttl = "2h"
token_max_expiration_ttl = ""
}
leave_on_interrupt = false
leave_on_terminate = false
enable_syslog = false
syslog_facility = "1h"
disable_update_check = false
disable_anonymous_signature = true
consul {
client_service_name = "1h"
client_http_check_name = ""
tags = ["2h"]
address = "2h"
grpc_address = "1h"
timeout = "2h"
share_ssl = true
verify_ssl = false
ca_file = "1h"
}
ui {
content_security_policy {
connect_src = ["1h"]
script_src = []
style_src = ["1h"]
}
consul {
ui_url = "1h"
}
vault {
}
label {
}
}
tls {
http = false
rpc = true
ca_file = ""
distrusted_ca_file = "2h"
key_file = ""
tls_cipher_suites = ""
tls_min_version = "1h"
}
sentinel {
}
autopilot {
last_contact_threshold = ""
max_trailing_logs = 5
min_quorum = 5
enable_custom_upgrades = false
target_voters = 5
standby_failover_after = "1h"
}
plugin "one" {
args = ["1h"]
config {}
}
