locals {
  is_main = terraform.workspace == "main"

  endpoint = format(
    "%s.dsql.%s.on.aws",
    aws_dsql_cluster.main.identifier,
    data.aws_region.current.region,
  )
}
