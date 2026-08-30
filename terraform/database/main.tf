data "aws_region" "current" {}

resource "aws_dsql_cluster" "main" {
  deletion_protection_enabled = local.is_main
}
