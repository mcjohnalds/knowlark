provider "aws" {
  region = var.region
}

resource "aws_dsql_cluster" "test" {
  deletion_protection_enabled = false
}

output "test_cluster_endpoint" {
  value = "${aws_dsql_cluster.test.identifier}.dsql.${var.region}.on.aws"
}
