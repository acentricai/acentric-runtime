output "url" {
  description = "Where people and machines reach the server."
  value       = "https://${local.domain}"
}

output "ip" {
  description = "The server's address, which domain points at."
  value       = aws_eip.server.public_ip
}

output "instance_id" {
  description = "The instance, for Session Manager: aws ssm start-session --target <it>."
  value       = aws_instance.server.id
}

output "backup_url" {
  description = "Where in the bucket the server's backups are copied to."
  value       = "s3://${aws_s3_bucket.backups.bucket}/acentric"
}

output "data_volume_id" {
  description = "The volume everything the server keeps is on, which is snapshotted every day."
  value       = aws_ebs_volume.data.id
}

output "admin_key_command" {
  description = "Says the API key that may do everything."
  value       = "aws ssm get-parameter --region ${var.region} --name ${aws_ssm_parameter.admin_key.name} --with-decryption --query Parameter.Value --output text"
}

output "secret_key_command" {
  description = "Says the secrets key, for a copy kept somewhere other than this account."
  value       = "aws ssm get-parameter --region ${var.region} --name ${aws_ssm_parameter.secret_key.name} --with-decryption --query Parameter.Value --output text"
}

output "setup_token_command" {
  description = "Asks the instance for the setup token that makes the server's owner, once it has started: the command's output, by its ID, has it (aws ssm get-command-invocation)."
  value       = "aws ssm send-command --region ${var.region} --instance-ids ${aws_instance.server.id} --document-name AWS-RunShellScript --parameters 'commands=[\"journalctl -u acentric-server --no-pager | grep -m1 setup_token\"]' --query Command.CommandId --output text"
}
