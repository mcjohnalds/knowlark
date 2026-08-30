output "main_cluster_arn" {
  value = aws_dsql_cluster.main.arn
}

output "main_cluster_endpoint" {
  value = local.endpoint
}
