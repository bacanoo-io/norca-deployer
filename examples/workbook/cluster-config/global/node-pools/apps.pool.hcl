# The clients that run the jobs of the namespace apps join this pool
# (node_pool = "apps" in their client block). A pool is removed from the
# workbook only after its nodes and jobs have left it: the servers refuse
# to delete a pool in use.
node_pool "apps" {
  description = "Clients of the namespace apps"

  meta = {
    team = "apps"
  }
}
