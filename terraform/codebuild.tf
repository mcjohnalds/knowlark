data "aws_iam_policy_document" "codebuild_assume_role" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["codebuild.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "deploy" {
  name_prefix        = "${var.name}-deploy-"
  assume_role_policy = data.aws_iam_policy_document.codebuild_assume_role.json
}

resource "aws_iam_role_policy_attachment" "deploy" {
  role       = aws_iam_role.deploy.name
  policy_arn = "arn:${local.partition}:iam::aws:policy/AdministratorAccess"
}

resource "aws_cloudwatch_log_group" "deploy" {
  name              = "/aws/codebuild/${var.name}-deploy"
  retention_in_days = 30
}

resource "aws_codebuild_project" "deploy" {
  name                   = "${var.name}-deploy"
  description            = "Check, test, and apply Cram MCP."
  service_role           = aws_iam_role.deploy.arn
  build_timeout          = 30
  concurrent_build_limit = 1

  source {
    type      = "S3"
    location  = "${aws_s3_bucket.build.bucket}/source/source.zip"
    buildspec = "buildspec.yml"
  }

  artifacts {
    type = "NO_ARTIFACTS"
  }

  environment {
    type         = "ARM_CONTAINER"
    compute_type = "BUILD_GENERAL1_LARGE"
    image        = "aws/codebuild/amazonlinux-aarch64-standard:3.0"

    environment_variable {
      name  = "CACHE_BUCKET"
      value = aws_s3_bucket.build.bucket
    }

    environment_variable {
      name  = "TEST_CLUSTER_ENDPOINT"
      value = local.test_dsql
    }
  }

  logs_config {
    cloudwatch_logs {
      group_name = aws_cloudwatch_log_group.deploy.name
    }
  }

  depends_on = [aws_cloudwatch_log_group.deploy]
}
