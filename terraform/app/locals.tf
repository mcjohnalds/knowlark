locals {
  is_main = terraform.workspace == "main"
  prefix  = "knowlark-${terraform.workspace}"

  test_domain = "test.${var.domain}"

  base_url     = "https://${var.domain}"
  from_address = "no-reply@${var.domain}"
  test_address = "test@${local.test_domain}"

  main_dsql = (
    data.terraform_remote_state.database.outputs.main_cluster_endpoint
  )
}
