moved {
  from = module.cdn[0]
  to   = module.cdn
}

moved {
  from = module.ses_alerts[0]
  to   = module.ses_alerts
}

moved {
  from = aws_s3_bucket_lifecycle_configuration.build[0]
  to   = aws_s3_bucket_lifecycle_configuration.build
}

moved {
  from = aws_s3_bucket_lifecycle_configuration.test[0]
  to   = aws_s3_bucket_lifecycle_configuration.test
}
