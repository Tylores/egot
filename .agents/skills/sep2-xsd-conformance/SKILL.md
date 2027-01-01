---
name: sep2-xsd-conformance
description: Check IEEE 2030.5-2023 XML and HTTP conformance when adding or changing sep/ types, internal/*/handler endpoints, or internal/operator/ resource generation.
---

# Verify SEP XML and endpoint behavior

Run from the repository root. Read [the SEP rules](../../../sep/AGENTS.md).
Identify the affected Go type, producing handler, endpoint, HTTP method and
client consumer. For operator changes, follow the generated resource to its
SEP endpoint. The operator API itself uses JSON.

## 1. Check the normative definitions

Use `make fetch-ieee-schemas` if either cached file is missing. Keep both
artifacts out of Git. Inspect the exact type and resource in the cached 2023
files. For example, to locate the DERControl definition and its routes, run

```sh
grep -n 'name="DERControl"' .cache/ieee-2030.5/sep.xsd
grep -n 'derc' .cache/ieee-2030.5/sep_wadl.xml
```

Follow base types, referenced groups and restrictions in the XSD. Record
element order, required attributes, minOccurs, maxOccurs, widths, simple
content and the namespace. Follow WADL resource and method references for
the supported methods and response representations.

## 2. Exercise encoding and routing

- Compare the definition with `sep/sep.go`, `sep/utils.go` and the actual
  values constructed by the handler. Round-trip the changed fields in Go.
  Distinguish absent, zero and false. Check a required zero multiplier,
  explicit false controls, signed percent text and valid hexBinary mRIDs.
- Test malformed input and missing required fields. Check the HTTP status,
  SEP error body and absence of writes on rejection. Cover minimal embedded
  events where applicable. Verify Location, follow-up GET, HEAD and Allow.
- Extend `scripts/test_xsd_validation.py` for the affected representation.
  Create prerequisite data with the temporary PKI and loopback operator
  fixture. Add the route to `strict_paths` where appropriate. Assert the
  expected child and its value so an empty list cannot pass accidentally.
  Check tariff intervals, Bill, PPY, controls and reservation responses when
  their producers change.

## 3. Run and report

```sh
go test -race -count=1 ./sep ./internal/egotserver ./internal/routes ./internal/operator ./internal/.../handler
make validate-xsd
go test -race ./...
```

If schema validation skips or fails, inspect the reason with
`uv run pytest -v -rs scripts/test_xsd_validation.py`. Verify that
`test_egot_server_live_xml_validation_and_2023_schema_audit` executed.
Report the types, paths, methods, assertions and command results. If schema
files are unavailable, run the independent Go checks and identify which live
XML checks remain unverified.
