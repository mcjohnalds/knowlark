resource "aws_sns_topic" "main" {
  name = "${var.name}-ses-alerts"
}

resource "aws_sns_topic_subscription" "main" {
  topic_arn = aws_sns_topic.main.arn
  protocol  = "email"
  endpoint  = "john@adowen.com"
}

data "aws_iam_policy_document" "publish" {
  statement {
    principals {
      type        = "Service"
      identifiers = ["ses.amazonaws.com"]
    }

    actions   = ["sns:Publish"]
    resources = [aws_sns_topic.main.arn]

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [var.account]
    }

    condition {
      test     = "StringEquals"
      variable = "aws:SourceArn"
      values   = [var.identity_arn]
    }
  }
}

resource "aws_sns_topic_policy" "main" {
  arn    = aws_sns_topic.main.arn
  policy = data.aws_iam_policy_document.publish.json
}

resource "aws_ses_identity_notification_topic" "main" {
  for_each = toset(["Bounce", "Complaint"])

  identity                 = var.identity_name
  notification_type        = each.key
  topic_arn                = aws_sns_topic.main.arn
  include_original_headers = true

  depends_on = [aws_sns_topic_policy.main]
}
