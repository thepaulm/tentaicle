terraform {
  required_version = ">= 1.8"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
}

provider "aws" {
  region = var.region
}

data "aws_partition" "current" {}

data "aws_subnet" "public" {
  id = var.public_subnet_id
}

data "aws_ssm_parameter" "ubuntu" {
  name = "/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id"
}

locals {
  ecr_domain = split("/", var.image)[0]
  secret_arns = compact([
    var.google_secret_arn, var.signing_secret_arn, var.next_signing_secret_arn,
    var.turn_shared_secret_arn
  ])
  config = merge({
    public_url              = "https://${var.hostname}"
    google_credentials_file = "/run/tentaicle/google.json"
    signing_key_file        = "/run/tentaicle/signing.key"
    ice_servers             = length(var.ice_urls) == 0 ? [] : [{ urls = var.ice_urls }]
    }, var.next_signing_secret_arn == "" ? {} : {
    next_signing_key_file = "/run/tentaicle/next.key"
    }, var.turn_shared_secret_arn == "" ? {} : {
    turn_mode               = "shared-secret"
    turn_shared_secret_file = "/run/tentaicle/turn.secret"
  })
}

resource "aws_security_group" "registry" {
  name_prefix = "tentaicle-"
  vpc_id      = data.aws_subnet.public.vpc_id
}

resource "aws_vpc_security_group_ingress_rule" "https" {
  for_each          = toset(["80", "443"])
  security_group_id = aws_security_group.registry.id
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "tcp"
  from_port         = tonumber(each.value)
  to_port           = tonumber(each.value)
}

resource "aws_vpc_security_group_egress_rule" "outbound" {
  security_group_id = aws_security_group.registry.id
  cidr_ipv4         = "0.0.0.0/0"
  ip_protocol       = "-1"
}

resource "aws_iam_role" "registry" {
  name_prefix = "tentaicle-"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow", Principal = { Service = "ec2.amazonaws.com" }, Action = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy_attachment" "ssm" {
  role       = aws_iam_role.registry.name
  policy_arn = "arn:${data.aws_partition.current.partition}:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

resource "aws_iam_role_policy" "runtime" {
  role = aws_iam_role.registry.name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat([
      { Effect = "Allow", Action = "secretsmanager:GetSecretValue", Resource = local.secret_arns },
      { Effect = "Allow", Action = "ecr:GetAuthorizationToken", Resource = "*" },
      { Effect = "Allow", Action = ["ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"], Resource = var.ecr_repository_arn }
      ], length(var.secrets_kms_key_arns) == 0 ? [] : [
      { Effect = "Allow", Action = "kms:Decrypt", Resource = var.secrets_kms_key_arns }
    ])
  })
}

resource "aws_iam_instance_profile" "registry" {
  name_prefix = "tentaicle-"
  role        = aws_iam_role.registry.name
}

resource "aws_ebs_volume" "state" {
  availability_zone = data.aws_subnet.public.availability_zone
  encrypted         = true
  type              = "gp3"
  size              = var.state_size_gib
  snapshot_id       = var.restore_snapshot_id
  tags              = { Name = "${var.hostname}-state", TentaicleBackup = var.hostname }

  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_instance" "registry" {
  ami                         = data.aws_ssm_parameter.ubuntu.value
  instance_type               = var.instance_type
  subnet_id                   = data.aws_subnet.public.id
  associate_public_ip_address = false
  iam_instance_profile        = aws_iam_instance_profile.registry.name
  vpc_security_group_ids      = [aws_security_group.registry.id]
  user_data_replace_on_change = true
  user_data = templatefile("${path.module}/bootstrap.sh.tftpl", {
    config       = jsonencode(local.config)
    hostname     = var.hostname
    volume       = replace(aws_ebs_volume.state.id, "-", "")
    region       = var.region
    google       = var.google_secret_arn
    signing      = var.signing_secret_arn
    next_signing = var.next_signing_secret_arn
    turn         = var.turn_shared_secret_arn
    image        = var.image
    ecr_domain   = local.ecr_domain
  })

  metadata_options {
    http_tokens = "required"
  }

  root_block_device {
    encrypted = true
  }

  tags       = { Name = var.hostname }
  depends_on = [aws_iam_role_policy.runtime, aws_iam_role_policy_attachment.ssm]
}

resource "aws_volume_attachment" "state" {
  device_name = "/dev/sdf"
  volume_id   = aws_ebs_volume.state.id
  instance_id = aws_instance.registry.id
}

resource "aws_eip" "registry" {
  domain = "vpc"
}

resource "aws_eip_association" "registry" {
  allocation_id = aws_eip.registry.id
  instance_id   = aws_instance.registry.id
}

resource "aws_route53_record" "registry" {
  zone_id = var.route53_zone_id
  name    = var.hostname
  type    = "A"
  ttl     = 60
  records = [aws_eip.registry.public_ip]
}

resource "aws_iam_role" "snapshots" {
  name_prefix = "tentaicle-dlm-"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow", Principal = { Service = "dlm.amazonaws.com" }, Action = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy_attachment" "snapshots" {
  role       = aws_iam_role.snapshots.name
  policy_arn = "arn:${data.aws_partition.current.partition}:iam::aws:policy/service-role/AWSDataLifecycleManagerServiceRole"
}

resource "aws_dlm_lifecycle_policy" "daily" {
  description        = "Daily encrypted Tentaicle state snapshots"
  execution_role_arn = aws_iam_role.snapshots.arn
  state              = "ENABLED"

  policy_details {
    resource_types = ["VOLUME"]
    target_tags    = { TentaicleBackup = var.hostname }
    schedule {
      name = "Daily"
      create_rule {
        interval      = 24
        interval_unit = "HOURS"
        times         = ["05:00"]
      }
      retain_rule {
        count = 7
      }
      copy_tags = true
    }
  }
  depends_on = [aws_iam_role_policy_attachment.snapshots]
}

output "registry_url" {
  value = "https://${var.hostname}"
}
output "instance_id" {
  value = aws_instance.registry.id
}
