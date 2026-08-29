output "site_url" {
  value = local.base_url
}

output "distribution_id" {
  value = one(aws_cloudfront_distribution.main[*].id)
}

output "mcp_url" {
  value = "${local.base_url}/mcp"
}

output "sign_in_url" {
  value = "${local.base_url}/sign-in"
}

output "from_email_address" {
  value = local.from_address
}

output "test_email_address" {
  value = local.test_address
}

output "test_inbox_rule_set" {
  value = data.aws_ses_active_receipt_rule_set.main.rule_set_name
}

output "main_cluster_endpoint" {
  value = local.main_dsql
}

output "test_cluster_endpoint" {
  value = local.test_dsql
}

output "test_bucket" {
  value = aws_s3_bucket.test.bucket
}

output "inbox_log_group" {
  value = aws_cloudwatch_log_group.lambda["inbox"].name
}

output "ops_function_name" {
  value = aws_lambda_function.lambda["ops"].function_name
}

output "signing_key_secret_id" {
  value = aws_secretsmanager_secret.signing_key.arn
}
