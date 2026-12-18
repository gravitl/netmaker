# Security Policy

Netmaker takes the security of its products and services seriously and welcomes responsible vulnerability disclosures from the security community.

## Supported Versions

Security and maintenance fixes are generally provided for the latest supported releases of Netmaker.

Netmaker may deliver security and maintenance fixes to existing release branches and container images without incrementing the product version.

Individual component builds may be identified by their build revision, Git commit SHA, or container image digest.

### Server patch identification

Server-only patches keep the product version (for example `v1.8.0`) and publish an immutable revision:

| Identifier | Example |
|---|---|
| Product / mutable image tag | `gravitl/netmaker:v1.8.0` (latest approved patch) |
| Immutable revision image tag | `gravitl/netmaker:v1.8.0-r2` |
| Immutable git revision tag | `v1.8.0-r2` |
| Runtime metadata | `/api/server/status` fields `version`, `build_revision`, `git_commit`, `build_date` |

The original product git tag (for example `v1.8.0`) is never moved. The first server patch for a release is revision `r2` (`r1` is the original release build). Patches are published with the **Server Patch Release** workflow; rollbacks use **Server Patch Rollback**.

Security researchers should validate their findings against the latest patched build and corresponding supported release branch. Reports based on an original release tag may reference issues that have already been addressed.

Customers are encouraged to keep their deployments updated with the latest patched builds of supported releases.

## Reporting a Vulnerability

Security vulnerabilities should be reported to [security@netmaker.io](mailto\:security@netmaker.io).

Reports should include:

- Affected product, version, and component.
- Affected build revision or Git commit, where available.
- A clear description of the vulnerability.
- Reproducible steps or a proof of concept.
- Demonstrated security impact and exploitation prerequisites.

Reports based solely on automated scanning or theoretical findings without sufficient supporting evidence may be deprioritised.

Please avoid submitting multiple reports for the same underlying vulnerability.

## Vulnerability Assessment and Remediation

Netmaker assesses and prioritises reported vulnerabilities based on severity, exploitability, affected components, and potential impact.

Confirmed vulnerabilities are addressed through our internal vulnerability management process. Security fixes may be delivered through component-specific patches or subsequent product releases.

Reports concerning previously resolved vulnerabilities may be classified as duplicates.

Due to the volume of submissions, Netmaker does not guarantee individual responses, ongoing status updates, or specific remediation timelines for every report. We may contact reporters when additional information is required.

Security advisories will be published where appropriate, identifying affected versions, fixed builds, and recommended remediation steps.

## Responsible Disclosure

Researchers are expected to:

- Conduct testing only within authorised environments.
- Avoid accessing, modifying, or exposing customer data.
- Avoid disrupting Netmaker services, infrastructure, or other users.
- Avoid destructive testing, unsolicited bulk communications, and abuse of production services.
- Provide Netmaker a reasonable opportunity to investigate and remediate reported vulnerabilities before public disclosure.

## Bug Bounty

Netmaker does not currently operate a formal bug bounty program. Submission of a vulnerability report does not establish any entitlement to financial compensation.

## Cybersecurity Incidents

Cybersecurity incidents affecting Netmaker services or customer data are handled separately under our [Cybersecurity Incident Disclosure Policy](https://www.netmaker.io/cybersecurity-incident-disclosure-policy).

Nothing in this policy limits Netmaker's applicable legal, regulatory, or contractual obligations.
