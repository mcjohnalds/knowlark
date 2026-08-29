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
  is_main = terraform.workspace == "main"

  endpoint = format(
    "%s.dsql.%s.on.aws",
    aws_dsql_cluster.main.identifier,
    data.aws_region.current.region,
  )
}

resource "aws_dsql_cluster" "main" {
  deletion_protection_enabled = local.is_main
}
