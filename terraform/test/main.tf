provider "aws" {
  region = var.region
}

resource "aws_dsql_cluster" "main" {
  deletion_protection_enabled = false
}

output "cluster_endpoint" {
  value = "${aws_dsql_cluster.main.identifier}.dsql.${var.region}.on.aws"
}
