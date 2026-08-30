data "aws_region" "current" {}

resource "aws_dsql_cluster" "main" {
  deletion_protection_enabled = var.enable_deletion_protection
}
