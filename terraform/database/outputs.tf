output "main_cluster_endpoint" {
  value = local.endpoint
}

output "main_cluster_arn" {
  value = aws_dsql_cluster.main.arn
}
