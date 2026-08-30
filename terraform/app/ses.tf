locals {
  mail_from_domain = "mail.${var.domain}"

  dkim_tokens = sort(
    aws_sesv2_email_identity.main.dkim_signing_attributes[0].tokens
  )

  test_dkim_tokens = sort(
    aws_sesv2_email_identity.test.dkim_signing_attributes[0].tokens
  )
}

data "aws_ses_active_receipt_rule_set" "main" {}

resource "aws_sesv2_email_identity" "main" {
  email_identity = var.domain
}

resource "aws_route53_record" "dkim" {
  count = 3

  zone_id = data.aws_route53_zone.main.zone_id
  name    = "${local.dkim_tokens[count.index]}._domainkey.${var.domain}"
  type    = "CNAME"
  ttl     = 300
  records = ["${local.dkim_tokens[count.index]}.dkim.amazonses.com"]
}

resource "aws_sesv2_email_identity_mail_from_attributes" "main" {
  email_identity         = aws_sesv2_email_identity.main.email_identity
  mail_from_domain       = local.mail_from_domain
  behavior_on_mx_failure = "USE_DEFAULT_VALUE"
}

resource "aws_route53_record" "mail_from" {
  zone_id = data.aws_route53_zone.main.zone_id
  name    = local.mail_from_domain
  type    = "MX"
  ttl     = 300
  records = [
    "10 feedback-smtp.${data.aws_region.current.region}.amazonses.com"
  ]
}

resource "aws_route53_record" "mail_from_spf" {
  zone_id = data.aws_route53_zone.main.zone_id
  name    = local.mail_from_domain
  type    = "TXT"
  ttl     = 300
  records = ["v=spf1 include:amazonses.com ~all"]
}

module "ses_alerts" {
  count = var.enable_ses_alerts ? 1 : 0

  source        = "./modules/ses_alerts"
  name          = local.prefix
  account       = data.aws_caller_identity.current.account_id
  identity_name = aws_sesv2_email_identity.main.email_identity
  identity_arn  = aws_sesv2_email_identity.main.arn
}

resource "aws_sesv2_email_identity" "test" {
  email_identity = local.test_domain
}

resource "aws_route53_record" "test_dkim" {
  count = 3

  zone_id = data.aws_route53_zone.main.zone_id

  name = format(
    "%s._domainkey.%s",
    local.test_dkim_tokens[count.index],
    local.test_domain
  )

  type    = "CNAME"
  ttl     = 300
  records = ["${local.test_dkim_tokens[count.index]}.dkim.amazonses.com"]
}

resource "aws_route53_record" "mail" {
  zone_id = data.aws_route53_zone.main.zone_id
  name    = local.test_domain
  type    = "MX"
  ttl     = 300
  records = [
    "10 inbound-smtp.${data.aws_region.current.region}.amazonaws.com"
  ]
}

resource "aws_s3_bucket" "test" {
  bucket = format(
    "%s-test-%s-%s",
    local.prefix,
    data.aws_caller_identity.current.account_id,
    data.aws_region.current.region,
  )

  force_destroy = !var.enable_deletion_protection
}

resource "aws_s3_bucket_ownership_controls" "test" {
  bucket = aws_s3_bucket.test.id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_public_access_block" "test" {
  bucket                  = aws_s3_bucket.test.id
  block_public_acls       = true
  ignore_public_acls      = true
  block_public_policy     = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_lifecycle_configuration" "test" {
  count = var.enable_bucket_expiry ? 1 : 0

  bucket = aws_s3_bucket.test.id

  rule {
    id     = "expire-old-objects"
    status = "Enabled"

    filter {}

    expiration {
      days = 7
    }

    abort_incomplete_multipart_upload {
      days_after_initiation = 1
    }
  }
}

data "aws_iam_policy_document" "test_inbox" {
  statement {
    principals {
      type        = "Service"
      identifiers = ["ses.amazonaws.com"]
    }

    actions   = ["s3:PutObject"]
    resources = ["${aws_s3_bucket.test.arn}/mail/*"]

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [data.aws_caller_identity.current.account_id]
    }
  }
}

resource "aws_s3_bucket_policy" "test_inbox" {
  bucket = aws_s3_bucket.test.id
  policy = data.aws_iam_policy_document.test_inbox.json
}

resource "aws_ses_receipt_rule" "test_inbox" {
  name          = "${local.prefix}-test-inbox"
  rule_set_name = data.aws_ses_active_receipt_rule_set.main.rule_set_name
  enabled       = true
  scan_enabled  = false
  recipients    = [local.test_address]

  s3_action {
    bucket_name       = aws_s3_bucket.test.bucket
    object_key_prefix = "mail/"
    position          = 1
  }

  depends_on = [aws_s3_bucket_policy.test_inbox]
}
