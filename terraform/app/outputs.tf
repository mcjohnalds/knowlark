output "site_url" {
  value = local.base_url
}

output "mcp_url" {
  value = "${local.base_url}/mcp"
}

output "sign_in_url" {
  value = "${local.base_url}/login"
}

output "from_email_address" {
  value = local.from_address
}

output "test_email_address" {
  value = local.test_address
}

output "test_inbox_rule_set" {
  value = aws_ses_receipt_rule_set.test_inbox.rule_set_name
}

output "main_cluster_endpoint" {
  value = local.main_dsql
}

output "test_bucket" {
  value = aws_s3_bucket.test.bucket
}

output "site_bucket" {
  value = aws_s3_bucket.site.bucket
}

output "inspector_client_id" {
  value = format(
    "https://%s/mcp-inspector.json",
    aws_s3_bucket.test.bucket_regional_domain_name,
  )
}
