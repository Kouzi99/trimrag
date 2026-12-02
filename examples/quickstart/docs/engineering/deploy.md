# Deployment runbook

## Releasing
Tag the commit with vX.Y.Z; CI builds and pushes the image. Production deploys every Tuesday.

## Rollback
Redeploy the previous image tag and post in #incidents.
