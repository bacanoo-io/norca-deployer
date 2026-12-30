# testdata/gen/main.go writes this file.
region = "1h"
datacenter = ""
plugin_dir = "1h"
log_file = ""
log_include_location = false
log_rotate_max_files = 0
bind_addr = "1h"
enable_debug = true
ports {
rpc = 5
bus_cluster = 0
bus_leafnode = 5
}
addresses {
http = "1h"
serf = "1h"
}
advertise {
rpc = "2h"
serf = "2h"
}
client {
state_dir = "2h"
servers = ["1h"]
node_pool = "1h"
options {
 a = "1h"
}
cpu_total_compute = 5
memory_total_mb = 0
disk_total_mb = 0
disk_free_mb = 6
reservable_cores = "1h"
max_kill_timeout = "2h"
dynamic_user_max = 0
state_store = ""
client_max_port = 5
max_dynamic_port = 0
reserved {
cpu = 6
disk = 0
reserved_ports = "2h"
}
gc_interval = ""
gc_disk_usage_threshold = 0
gc_max_allocs = 6
no_host_uuid = false
disable_remote_exec = false
template {
max_stale = "1h"
block_query_wait = "1h"
wait_bounds {
max = "1h"
}
consul_retry {
max_backoff = "2h"
}
vault_retry {
backoff = "2h"
}
nomad_retry {
backoff = "1h"
}
}
server_join {
retry_max = 0
retry_interval = "2h"
}
host_volume "two" {
path = "1h"
}
cni_path = "1h"
bridge_network_subnet = "1h"
host_network "one" {
}
host_network "two" {
interface = ""
}
native_service_discovery {
}
dns {
domain = ""
consul_compat = false
}
bus {
}
usage {
app_metrics = false
}
secrets {
route "one" {
}
vault_kv "two" {
path = "1h"
}
}
artifact {
http_read_timeout = "1h"
http_max_size = "2h"
gcs_timeout = ""
git_timeout = "1h"
hg_timeout = "1h"
s3_timeout = "2h"
decompression_file_count_limit = 6
disable_filesystem_isolation = false
}
drain_on_shutdown {
ignore_system_jobs = false
force = false
}
alloc_migrate {
mode = "2h"
port = 5
}
}
server {
enabled = false
auto_revert_bound_policies = ""
protocol_version = 0
worker_shutdown_timeout = "1h"
job_gc_threshold = ""
eval_gc_threshold = ""
batch_eval_gc_threshold = "1h"
acl_token_gc_threshold = "1h"
root_key_gc_interval = ""
root_key_gc_threshold = "1h"
root_key_rotation_threshold = "1h"
heartbeat_grace = ""
min_heartbeat_ttl = ""
max_heartbeats_per_second = 0
failover_heartbeat_ttl = "1h"
start_join = ["2h"]
retry_join = []
retry_interval = "1h"
rejoin_after_leave = false
encrypt = "1h"
server_join {
retry_join = []
retry_interval = ""
}
default_scheduler_config {
memory_oversubscription_enabled = true
reject_job_registration = true
pause_eval_broker = false
}
plan_rejection_tracker {
enabled = false
node_window = ""
}
event_buffer_size = 6
license_path = "2h"
deploy_query_rate_limit = 0
badger {
profile = "1h"
mem_table_size_mb = 6
num_memtables = 6
num_level_zero_tables = 6
value_log_gc_interval = "2h"
value_threshold_kb = 6
value_log_file_size_mb = 0
}
raft_trailing_logs = 0
job_default_priority = 0
job_max_source_size = "2h"
autoscaler {
enabled = true
default_engine = "2h"
min_eval_interval = ""
default_cooldown = "1h"
plugin_dir = "2h"
settle_timeout = "2h"
hold_warn = "2h"
metrics_window = ""
client_metrics_interval = ""
apm "two" {
driver = "1h"
args = ["1h"]
}
}
backup {
enabled = false
jitter = "1h"
timeout = ""
retry_interval = "2h"
part_size = "2h"
require_approval = true
approval_ttl = ""
destination "one" {
bucket = ""
prefix = "1h"
region = "1h"
force_path_style = false
access_key = "1h"
secret_key = ""
kms_key = "1h"
encryption {
kms_key = "2h"
}
prune = true
}
destination "two" {
endpoint = "2h"
bucket = "2h"
region = ""
access_key = "2h"
secret_key = "2h"
profile = "1h"
ca_file = ""
encryption {
recipients = []
}
}
encryption {
mode = "1h"
kms_key = "1h"
}
retention {
}
signing {
}
}
bus {
enabled = true
max_memory = "2h"
rigger_logs_max_bytes = "2h"
rigger_logs_max_age = ""
events {
enabled = false
subject_prefix = "2h"
max_consumers = 6
}
leafnodes {
}
}
metrics_store {
enabled = false
host_retention = "2h"
partition_duration = ""
sample_interval = "1h"
wal_buffered_size = 6
}
secrets {
audit_file = "2h"
audit_rotate_bytes = 5
audit_rotate_max_files = 5
}
mtls {
enabled = false
trust_domain = "2h"
ca_cert_ttl = ""
ca_activation_delay = ""
}
keyring {
seal "one" {
threshold = 6
shares = 5
}
seal "two" {
shares = 5
}
}
native_service_discovery {
default_overflow_fraction = 6
}
}
acl {
enabled = false
token_ttl = "2h"
policy_ttl = ""
token_min_expiration_ttl = ""
token_max_expiration_ttl = "2h"
}
disable_update_check = false
disable_anonymous_signature = true
consul {
server_service_name = "2h"
client_http_check_name = "2h"
auto_advertise = true
checks_use_advertise = false
grpc_address = "1h"
allow_unauthenticated = false
ssl = true
share_ssl = false
ca_file = "2h"
cert_file = ""
server_auto_join = false
client_auto_join = false
}
vault {
create_from_role = "1h"
task_token_ttl = "2h"
address = ""
ca_path = "1h"
cert_file = ""
key_file = "1h"
tls_server_name = ""
}
tls {
http = true
verify_server_hostname = true
cert_file = "1h"
distrusted_ca_file = "1h"
key_file = "1h"
tls_cipher_suites = "1h"
tls_min_version = ""
}
http_api_response_headers {
 a = "1h"
}
autopilot {
cleanup_dead_servers = true
min_quorum = 5
enable_redundancy_zones = false
disable_upgrade_migration = false
}
plugin "two" {
args = ["2h"]
}
limits {
http_max_conns_per_client = 5
rpc_handshake_timeout = "1h"
token_read_requests_per_second = 5
token_write_requests_per_second = 6
parse_max_memory = "1h"
parse_max_time = "1h"
}
