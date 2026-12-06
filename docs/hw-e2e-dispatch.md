# Dispatching the hardware E2E from GitHub Actions

The `hw-e2e.yaml` workflow has run green driven locally (`hack/hw-e2e.sh`,
first on 2026-08-05, cluster `kubeneuron-e2e10`; most recently on 2026-09-13
and 2026-09-14), but has never been dispatched from
GitHub Actions itself: that needs an AWS IAM OIDC role, which is deliberately
NOT created by any script in this repo — it is durable account infrastructure
a human sets up once. This page is the exact recipe.

## 1. OIDC provider (once per account)

```sh
aws iam create-open-id-connect-provider \
  --url https://token.actions.githubusercontent.com \
  --client-id-list sts.amazonaws.com
```

## 2. Trust policy — two subjects: the lab run and the reaper

The E2E workflow declares `environment: gpu-lab`, so its token's `sub` is
`repo:<org>/<repo>:environment:gpu-lab`. The **reaper** — the out-of-band
cost watchdog — deliberately declares no environment (it must run without a
human approval gate, on a schedule), so its subject is the branch form
`repo:<org>/<repo>:ref:refs/heads/main`. Both must be trusted, or the one
workflow whose failure means "a paid cluster may be leaking" cannot even
authenticate.

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Principal": { "Federated": "arn:aws:iam::<ACCOUNT>:oidc-provider/token.actions.githubusercontent.com" },
    "Action": "sts:AssumeRoleWithWebIdentity",
    "Condition": {
      "StringEquals": {
        "token.actions.githubusercontent.com:aud": "sts.amazonaws.com"
      },
      "StringLike": {
        "token.actions.githubusercontent.com:sub": [
          "repo:<ORG>/<REPO>:environment:gpu-lab",
          "repo:<ORG>/<REPO>:ref:refs/heads/main"
        ]
      }
    }
  }]
}
```

Store the role ARN as a **repository** secret (`AWS_GPU_LAB_ROLE_ARN`), not
an environment secret: an environment secret is invisible to the reaper,
which declares no environment.

## 3. Permission policy — bounded to the e2e naming scheme

eksctl needs CloudFormation, EC2, and IAM role creation; bound every one:

- `aws:RequestedRegion` condition = `us-east-1` on everything.
- CloudFormation resources: `arn:aws:cloudformation:*:*:stack/eksctl-kubeneuron-e2e*`.
- EKS cluster names: `kubeneuron-e2e*`.
- `ec2:RunInstances` with an instance-type condition allowing only
  `g4dn.*` and `m6i.large` (the CPU nodegroup).
- `iam:CreateRole`: the scripts set no permissions boundary, so a policy
  that requires `iam:PermissionsBoundary` makes cluster creation fail.
- `iam:CreateRole`, `TagRole`, `GetRole`, `ListRoleTags`,
  `UpdateAssumeRolePolicy`, `PutRolePolicy`, `ListRolePolicies`,
  `ListAttachedRolePolicies`, `DeleteRolePolicy`, `DetachRolePolicy` and
  `DeleteRole` resources: `arn:aws:iam::*:role/eksctl-kubeneuron-e2e*` and
  `arn:aws:iam::*:role/kubeneuron-e2e*` (the run-scoped recycle role).
- ECR: `ecr:GetAuthorizationToken` on `*`; `ecr:DescribeRepositories`,
  `CreateRepository`, `BatchDeleteImage` and the ECR push actions
  (`BatchCheckLayerAvailability`, `InitiateLayerUpload`, `UploadLayerPart`,
  `CompleteLayerUpload`, `PutImage`) on
  `arn:aws:ecr:us-east-1:*:repository/kubeneuron/*` (the repositories
  `kubeneuron/operator`, `kubeneuron/controller` and `kubeneuron/agent`).
- eksctl creates an IAM OIDC provider for the cluster and deletes it with
  the cluster; the role needs the IAM actions eksctl documents for that.
  The sweep does not delete a leftover OIDC provider.

## 4. Wire it

Set the role ARN as the repository secret `AWS_GPU_LAB_ROLE_ARN` (see above),
set the repository variable `HW_E2E_ENABLED=true` to arm the schedules, keep
the typed confirmation input, and require environment reviewers on
`gpu-lab`. That one variable arms both the 30-minute reaper and the weekly
E2E cron; while it is unset both scheduled jobs are skipped, and a manual
dispatch of the E2E workflow still runs. The first dispatched run proves reproducibility
without a workstation.
