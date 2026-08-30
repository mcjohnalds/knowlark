output "distribution_id" {
  value = aws_cloudfront_distribution.main.id
}

output "log_bucket" {
  value = aws_s3_bucket.logs.bucket
}
