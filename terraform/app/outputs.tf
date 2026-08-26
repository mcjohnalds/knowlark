output "site_url" {
  value = local.site_url
}

output "distribution_id" {
  value = one(aws_cloudfront_distribution.main[*].id)
}

output "mcp_url" {
  value = "${local.site_url}/mcp"
}

output "sign_in_url" {
  value = "${local.site_url}/sign-in"
}

output "from_email_address" {
  value = local.from_address
}

output "test_email_address" {
  value = local.test_address
}

output "test_inbox_rule_set" {
  value = one(aws_ses_receipt_rule_set.test_inbox[*].rule_set_name)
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
