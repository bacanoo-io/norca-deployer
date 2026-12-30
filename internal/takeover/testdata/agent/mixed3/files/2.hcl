# testdata/gen/main.go writes this file.
datacenter = "2h"
name = "1h"
log_json = false
log_file = ""
log_rotate_bytes = 0
log_rotate_max_files = 5
enable_debug = false
addresses {
http = "2h"
}
advertise {
http = "1h"
rpc = "1h"
}
server {
enabled = false
auto_revert_bound_policies = ""
bootstrap_expect = 5
protocol_version = 0
raft_multiplier = 5
job_gc_interval = ""
job_gc_threshold = "1h"
eval_gc_threshold = "2h"
deployment_gc_threshold = "1h"
csi_volume_claim_gc_threshold = "2h"
root_key_rotation_threshold = ""
heartbeat_grace = ""
max_heartbeats_per_second = 5
failover_heartbeat_ttl = "1h"
retry_max = 6
retry_interval = "1h"
upgrade_version = "2h"
default_scheduler_config {
scheduler_algorithm = "1h"
preemption_config {
system_scheduler_enabled = true
service_scheduler_enabled = false
}
memory_oversubscription_enabled = false
reject_job_registration = false
}
plan_rejection_tracker {
node_threshold = 5
node_window = "2h"
}
event_buffer_size = 5
search {
fuzzy_enabled = false
min_term_length = 0
}
deploy_query_rate_limit = 0
raft_store = "1h"
badger {
profile = "2h"
mem_table_size_mb = 0
num_level_zero_tables = 5
num_compactors = 6
index_cache_size_mb = 6
compression = "2h"
}
raft_boltdb {
}
raft_snapshot_threshold = 6
raft_snapshot_interval = "1h"
job_max_priority = 5
autoscaler {
enabled = false
min_eval_interval = ""
rate_limit = 0
rate_limit_burst = 5
settle_timeout = ""
metrics_window = ""
apm "one" {
namespaces = ["2h"]
}
strategy "two" {
}
}
backup {
enabled = false
interval = ""
timeout = ""
retry_interval = "2h"
verify_checksum = false
browse_cache_ttl = "2h"
approval_ttl = ""
destination "one" {
bucket = "1h"
access_key = ""
credentials_file = ""
profile = ""
ca_file = ""
sse = "1h"
kms_key = ""
encryption {
mode = ""
kms_key = ""
}
prune = false
}
encryption {
}
}
bus {
enabled = false
max_payload = ""
rigger_logs_max_bytes = ""
rigger_logs_max_age = ""
rigger_bundles_max_bytes = ""
events {
enabled = false
max_bytes = "1h"
max_consumers = 0
topics = []
}
leafnodes {
}
}
metrics_store {
enabled = false
retention = "1h"
host_retention = "2h"
partition_duration = "1h"
sample_interval = "1h"
wal_buffered_size = 5
}
rebalancer {
enabled = false
max_concurrent_drains = 5
drain_timeout = "2h"
fragmentation_threshold = 6
max_target_utilization = 5
min_pool_nodes = 5
cancel_on_blocked_evals = false
trigger = "1h"
}
secrets {
audit_rotate_bytes = 6
audit_rotate_duration = "2h"
audit_rotate_max_files = 6
vault_fallback = false
expiry_warning = "2h"
operator_max_concurrent = 6
operator_timeout = "2h"
}
mtls {
enabled = false
leaf_cert_ttl = "1h"
ca_activation_delay = ""
}
keyring {
seal "one" {
threshold = 0
shares = 0
}
seal "two" {
threshold = 0
shares = 0
}
}
native_service_discovery {
default_overflow_fraction = 6
}
}
acl {
enabled = false
token_max_expiration_ttl = "1h"
}
telemetry {
prometheus {
enabled = false
expiration = ""
}
otlp {
}
collection_interval = ""
publish_allocation_metrics = true
publish_node_metrics = true
prefix_filter = ["1h"]
filter_default = false
disable_dispatched_job_summary_metrics = false
disable_rpc_rate_metrics_labels = false
}
leave_on_interrupt = false
leave_on_terminate = false
syslog_facility = "1h"
disable_anonymous_signature = false
vault {
token = "1h"
task_token_ttl = ""
ca_file = "1h"
key_file = ""
tls_skip_verify = true
}
ui {
consul {
ui_url = "1h"
}
vault {
ui_url = "2h"
}
}
tls {
http = false
distrusted_ca_file = "1h"
verify_https_client = false
tls_cipher_suites = ""
tls_min_version = "1h"
}
http_api_response_headers {}
sentinel {
}
autopilot {
cleanup_dead_servers = true
max_trailing_logs = 6
enable_redundancy_zones = false
disable_upgrade_migration = false
target_voters = 6
standby_cooldown = "1h"
}
plugin "two" {
}
limits {
rpc_handshake_timeout = "2h"
token_read_requests_per_second = 0
token_write_requests_per_second = 6
parse_max_request_size = "2h"
}
