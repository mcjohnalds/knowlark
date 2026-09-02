resource "aws_wafv2_web_acl" "main" {
  region = "us-east-1"
  name   = var.name
  scope  = "CLOUDFRONT"

  default_action {
    allow {}
  }

  rule {
    name     = "rate-limit"
    priority = 0

    action {
      block {}
    }

    statement {
      rate_based_statement {
        aggregate_key_type    = "CONSTANT"
        limit                 = 300000
        evaluation_window_sec = 300

        scope_down_statement {
          not_statement {
            statement {
              geo_match_statement {
                country_codes = ["AQ"]
              }
            }
          }
        }
      }
    }

    visibility_config {
      cloudwatch_metrics_enabled = true
      metric_name                = "${var.name}-rate-limit"
      sampled_requests_enabled   = true
    }
  }

  visibility_config {
    cloudwatch_metrics_enabled = true
    metric_name                = var.name
    sampled_requests_enabled   = true
  }
}

resource "terraform_data" "pricing_plan" {
  triggers_replace = [
    aws_cloudfront_distribution.main.arn,
    aws_wafv2_web_acl.main.arn,
  ]

  provisioner "local-exec" {
    command = format(
      "%s/pricing-plan.sh subscribe %s %s",
      path.module,
      self.triggers_replace[0],
      self.triggers_replace[1],
    )
  }

  provisioner "local-exec" {
    when = destroy

    command = format(
      "%s/pricing-plan.sh cancel %s",
      path.module,
      self.triggers_replace[0],
    )
  }
}
