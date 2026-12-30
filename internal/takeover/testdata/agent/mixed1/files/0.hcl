# testdata/gen/main.go writes this file.
region = "2h"
datacenter = ""
name = "1h"
plugin_dir = "1h"
log_level = "2h"
log_json = false
log_include_location = false
log_rotate_bytes = 5
log_rotate_max_files = 5
ports {
http = 0
bus = 6
bus_leafnode = 6
}
addresses {
http = ""
}
server {
enabled = false
auto_revert_bound_policies = "2h"
bootstrap_expect = 0
protocol_version = 0
raft_multiplier = 0
job_gc_threshold = ""
batch_eval_gc_threshold = "2h"
deployment_gc_threshold = ""
csi_volume_claim_gc_interval = "1h"
csi_volume_claim_gc_threshold = "2h"
acl_token_gc_threshold = ""
object_tombstone_gc_threshold = "2h"
heartbeat_grace = "1h"
min_heartbeat_ttl = "1h"
start_join = []
retry_max = 5
redundancy_zone = "2h"
default_scheduler_config {
preemption_config {
system_scheduler_enabled = false
service_scheduler_enabled = true
}
memory_oversubscription_enabled = true
reject_job_registration = false
pause_eval_broker = false
}
plan_rejection_tracker {
node_threshold = 0
node_window = "2h"
}
enable_event_broker = true
deploy_query_rate_limit = 0
badger {
num_level_zero_tables = 0
num_level_zero_tables_stall = 6
num_compactors = 5
block_cache_size_mb = 5
index_cache_size_mb = 0
value_log_gc_interval = "2h"
value_log_file_size_mb = 0
compression = "2h"
}
raft_boltdb {
}
raft_snapshot_interval = "1h"
autoscaler {
enabled = true
eval_workers = 0
reported_ttl_max = "2h"
apm "one" {
driver = ""
}
node_scaling {
interval = "2h"
pool "two" {
expander = "2h"
max_nodes = 5
}
}
}
rebalancer {
dry_run = true
interval = "1h"
max_concurrent_drains = 0
drain_timeout = "2h"
fragmentation_threshold = 5
min_improvement = 0
max_candidate_utilization = 0
max_target_utilization = 5
max_score_loss = 6
node_cooldown = "1h"
scope = "1h"
}
rigger {
fetch_file_max_bytes = "2h"
}
secrets {
audit_rotate_bytes = 6
expiry_warning = "2h"
}
mtls {
enabled = false
trust_domain = ""
ca_cert_ttl = "2h"
}
keyring {
seal "one" {
shares = 0
}
seal "two" {
shares = 6
}
}
native_service_discovery {
default_overflow_fraction = 5
}
}
acl {
enabled = false
policy_ttl = ""
token_max_expiration_ttl = "2h"
}
telemetry {
prometheus {
enabled = true
}
otlp {
compression = "2h"
timeout = ""
retry {
max_interval = ""
max_elapsed = "1h"
}
resource_attributes {
 b = "2h"
}
metrics {
}
traces {
sample_ratio = 0
exclude_rpc = ["2h"]
max_queue_size = 6
}
logs {
level = "1h"
events {
topics = ["2h"]
}
}
}
disable_hostname = true
collection_interval = ""
publish_node_metrics = false
prefix_filter = ["2h"]
disable_dispatched_job_summary_metrics = false
disable_rpc_rate_metrics_labels = false
}
leave_on_terminate = false
enable_syslog = false
consul {
server_service_name = "1h"
server_http_check_name = "2h"
server_serf_check_name = "1h"
auto_advertise = false
checks_use_advertise = false
grpc_address = "1h"
verify_ssl = false
cert_file = "1h"
key_file = "2h"
server_auto_join = false
namespace = "2h"
}
vault {
token = "2h"
create_from_role = ""
address = ""
ca_file = ""
ca_path = ""
key_file = "1h"
}
ui {
content_security_policy {
form_action = ["1h"]
frame_ancestors = []
img_src = ["1h"]
}
consul {
}
vault {
}
}
autopilot {
cleanup_dead_servers = false
max_trailing_logs = 5
enable_custom_upgrades = false
target_voters = 5
standby_failover_after = ""
}
limits {
http_max_conns_per_client = 6
token_read_burst = 0
parse_max_time = "2h"
parse_max_concurrent = 5
parse_max_request_size = "2h"
}
