---
'@nanohype/eks-agent-core': patch
---

`PlatformStatus` models `permissionsBoundaryArn`, the permissions boundary the operator is configured to create a Platform's tenant role with. It never comes from the role itself, so the two can be compared.
