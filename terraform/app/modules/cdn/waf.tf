removed {
  from = terraform_data.pricing_plan

  lifecycle {
    destroy = true
  }

  provisioner "local-exec" {
    when = destroy

    command = format(
      "%s/pricing-plan.sh cancel %s",
      path.module,
      self.triggers_replace[0],
    )
  }
}
