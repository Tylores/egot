# IEEE 2030.5-2023 XML and SEP handlers

Apply these rules to models here and their HTTP representations in
`internal/*/handler` and `internal/operator`. See the
[conformance skill](../.agents/skills/sep2-xsd-conformance/SKILL.md).

## Wire types and identifiers

- Match XSD sequence, cardinality, attributes, units and scalar widths.
  Keep `Int32` as `int32`, `PhaseCode` as `uint8` and `OneHourRangeType`
  as `int16`. Enforce schema bounds in addition to Go type limits.
- Preserve required zero values. A required `PowerOfTenMultiplierType` is a
  value field without `omitempty`. Use `*bool` for optional booleans and
  `sep.Bool(false)` for an explicit disconnect or de-energize command.
- Encode simple content as character data with `xml:",chardata"` or matching
  marshal and unmarshal methods. Round-trip `PerCentControlType` and
  `SignedPerCentControlType` as text, without nested primitive elements.
- Normalize generated mRIDs with `sep.NormalizeMRID` or `sep.NewMRID`.
  Reject malformed, odd-length or oversized hexBinary input with 400.
  Preserve valid identifiers on retry. Use `sep.EnsureEventID` before accessing
  promoted fields on a partially populated event.
- Use `sep.NewID()` for fresh IDs. Counts and second-resolution timestamps
  can collide after deletion or concurrent creation. Scope keys by resource
  and owner, using existing prefixes such as `frq:`, `curve:`, `derc:`, `edc:`
  and `lsa:`. Keep reads, writes and deletes consistent.

## HTTP behavior

- Decode with `sep.DecodeXML` and validate before mutation. Reject missing
  required bodies. Match validation on POST and PUT, including scaled power.
- Use `sep.WriteXML` without first sending 200. Return SEP errors through
  `sep.WriteError`. Preserve the root namespace and `application/sep+xml`.
- Return 201 with a resolvable Location on creation and 204 for successful
  bodyless PUT updates. HEAD follows GET status and headers without a body.
  Set Allow on 405. Use 501 for unknown methods and 404 for missing resources.
- Keep `internal/routes`, mux patterns and advertised links aligned. Filter by
  owner and resource before `sep.ApplyListQuery`. Check total and page counts.
  Share pre-marshaled DCAP bytes only while the payload is identical for all
  devices. Propagate startup marshaling errors.

Exercise `TestControlSimpleContent`, `TestStrictXML`, `TestCSIPResourceLifecycle`,
`TestSEPAccessBoundaries` and `TestLinksAndMuxParity` as applicable.
