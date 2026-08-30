locals {
  log_region = "us-east-1"

  log_prefix = format(
    "AWSLogs/%s/CloudFront",
    data.aws_caller_identity.current.account_id,
  )
}

data "aws_caller_identity" "current" {}

data "aws_partition" "current" {}

data "aws_region" "current" {}

resource "aws_s3_bucket" "logs" {
  bucket = format(
    "%s-cloudfront-logs-%s-%s",
    var.name,
    data.aws_caller_identity.current.account_id,
    data.aws_region.current.region,
  )

  force_destroy = !var.enable_deletion_protection
}

resource "aws_s3_bucket_ownership_controls" "logs" {
  bucket = aws_s3_bucket.logs.id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_public_access_block" "logs" {
  bucket                  = aws_s3_bucket.logs.id
  block_public_acls       = true
  ignore_public_acls      = true
  block_public_policy     = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_lifecycle_configuration" "logs" {
  bucket = aws_s3_bucket.logs.id

  rule {
    id     = "expire-old-objects"
    status = "Enabled"

    filter {}

    expiration {
      days = 90
    }

    abort_incomplete_multipart_upload {
      days_after_initiation = 1
    }
  }
}

data "aws_iam_policy_document" "write_logs" {
  statement {
    actions   = ["s3:PutObject"]
    resources = ["${aws_s3_bucket.logs.arn}/${local.log_prefix}/*"]

    principals {
      type        = "Service"
      identifiers = ["delivery.logs.amazonaws.com"]
    }

    condition {
      test     = "StringEquals"
      variable = "s3:x-amz-acl"
      values   = ["bucket-owner-full-control"]
    }

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [data.aws_caller_identity.current.account_id]
    }

    condition {
      test     = "ArnLike"
      variable = "aws:SourceArn"

      values = [
        format(
          "arn:%s:logs:%s:%s:delivery-source:*",
          data.aws_partition.current.partition,
          local.log_region,
          data.aws_caller_identity.current.account_id,
        ),
      ]
    }
  }
}

resource "aws_s3_bucket_policy" "logs" {
  bucket = aws_s3_bucket.logs.id
  policy = data.aws_iam_policy_document.write_logs.json
}

resource "aws_cloudwatch_log_delivery_source" "access" {
  region       = local.log_region
  name         = "${var.name}-access-logs"
  log_type     = "ACCESS_LOGS"
  resource_arn = aws_cloudfront_distribution.main.arn
}

resource "aws_cloudwatch_log_delivery_destination" "access" {
  region        = local.log_region
  name          = "${var.name}-access-logs"
  output_format = "json"

  delivery_destination_configuration {
    destination_resource_arn = aws_s3_bucket.logs.arn
  }
}

resource "aws_cloudwatch_log_delivery" "access" {
  region = local.log_region

  delivery_source_name = (
    aws_cloudwatch_log_delivery_source.access.name
  )

  delivery_destination_arn = (
    aws_cloudwatch_log_delivery_destination.access.arn
  )

  s3_delivery_configuration {
    suffix_path = "{yyyy}/{MM}/{dd}/{HH}"
  }

  depends_on = [aws_s3_bucket_policy.logs]
}
