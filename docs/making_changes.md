# Making changes

Keep Go command entry points small and put the implementation in internal
packages. Keep unit tests alongside the code they exercise. Use integration
tests for database and browser behavior.

Follow the [contract guidelines](contracts.md) when changing an API or
SQL query. Use the [development workflow](workflows.md) to build and
verify the change.

## Where to document a change

Keep `docs` for high-level overviews and the common steps a reader needs
to get started. Link only to other overviews here. Leave implementation
paths out of these pages.

Use each program's exact name, such as `webshotd`, `captured` or `egressd`.
Describe what it does without giving it a second name. When a Kubernetes
resource has a different name, say which program it runs.

Keep defaults, time intervals and limits in the code or configuration
that defines them. Explain what a setting controls. If readers need its
current value, point them to the definition from the nearby README.

Put detailed procedures in a README beside the tool, configuration or
tests they describe. Explain non-obvious decisions in comments next to
the code. Update the existing explanation when behavior changes and avoid
repeating it elsewhere.
