resource "aws_codebuild_project" "ci" {
  name         = "knowlark-ci"
  service_role = "arn:${local.partition}:iam::${local.account}:role/knowlark-ci"

  source {
    type      = "GITHUB"
    location  = "https://github.com/mcjohnalds/knowlark.git"
    buildspec = "version: 0.2\nphases:\n  build:\n    commands:\n      - true\n"
  }

  artifacts {
    type = "NO_ARTIFACTS"
  }

  environment {
    type         = "ARM_CONTAINER"
    image        = "aws/codebuild/amazonlinux-aarch64-standard:3.0"
    compute_type = "BUILD_GENERAL1_MEDIUM"
  }
}

resource "aws_codebuild_webhook" "ci" {
  project_name = aws_codebuild_project.ci.name
  build_type   = "BUILD"

  filter_group {
    filter {
      type    = "EVENT"
      pattern = "WORKFLOW_JOB_QUEUED"
    }
  }
}
