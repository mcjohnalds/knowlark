provider "aws" {
  default_tags {
    tags = {
      project   = "knowlark"
      workspace = terraform.workspace
    }
  }
}

data "aws_region" "current" {}

locals {
  endpoint = format(
    "%s.dsql.%s.on.aws",
    aws_dsql_cluster.main.identifier,
    data.aws_region.current.region,
  )
}

resource "aws_dsql_cluster" "main" {
  deletion_protection_enabled = false
}
