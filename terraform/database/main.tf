provider "aws" {
  default_tags {
    tags = {
      project   = "knowlark"
      workspace = terraform.workspace
    }
  }
}

data "aws_region" "current" {}

resource "aws_dsql_cluster" "main" {
  deletion_protection_enabled = local.is_main
}
