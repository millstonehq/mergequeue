# GitLab API request fixtures

GitLab publishes [OpenAPI v2](https://gitlab.com/gitlab-org/gitlab/-/raw/master/doc/api/openapi/openapi_v2.yaml).
The source snapshot fetched on 2026-12-15 UTC has SHA-256
`69ba56e715c37a6ddab59cc5187cf7eb26ae3d3020ae2be135ff79d8686addf3`.
`gitlab-openapi.json` pins the project operations used by the queue and their
request definitions, with response descriptions. kin-openapi converts it to
OpenAPI v3 for request validation.

`gitlab-docs.json` defines the requests and shows the relevant fields from the
documented response examples for operations outside the snapshot:

- [Merge a merge request](https://docs.gitlab.com/api/merge_requests/#merge-a-merge-request)
- [List merge request resource label events](https://docs.gitlab.com/api/resource_label_events/#list-project-merge-request-label-events)
- [List merge request discussions](https://docs.gitlab.com/api/discussions/#list-project-merge-request-discussion-items)
- [List merge request dependencies](https://docs.gitlab.com/api/merge_requests/#list-merge-request-dependencies)
- [List merge request notes](https://docs.gitlab.com/api/notes/#list-all-merge-request-notes)
- [Create a merge request note](https://docs.gitlab.com/api/notes/#create-a-merge-request-note)

List fixtures and the reviewers operation accept the API's offset pagination
parameters. Requests with an unknown query parameter or JSON field fail
validation.
