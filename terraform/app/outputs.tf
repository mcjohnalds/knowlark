output "cloudfront_log_bucket" {
  value = one(module.cdn[*].log_bucket)
}

output "distribution_id" {
  value = one(module.cdn[*].distribution_id)
}

output "from_email_address" {
  value = local.from_address
}

output "main_cluster_endpoint" {
  value = local.main_dsql
}

output "mcp_url" {
  value = "${local.base_url}/mcp"
}

output "ops_function_name" {
  value = aws_lambda_function.lambda["ops"].function_name
}

output "sign_in_url" {
  value = "${local.base_url}/sign-in"
}

output "signing_key_secret_id" {
  value = aws_secretsmanager_secret.signing_key.arn
}

output "site_url" {
  value = local.base_url
}

output "test_bucket" {
  value = aws_s3_bucket.test.bucket
}

output "test_cluster_endpoint" {
  value = format(
    "%s.dsql.%s.on.aws",
    aws_dsql_cluster.test.identifier,
    data.aws_region.current.region,
  )
}

output "test_email_address" {
  value = local.test_address
}

output "test_inbox_rule_set" {
  value = data.aws_ses_active_receipt_rule_set.main.rule_set_name
}
