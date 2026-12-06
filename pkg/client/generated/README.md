# Client generation

Run `make api-generate` with the repository's pinned Go toolchain and
`oapi-codegen-dd` version. Generated Go files and OpenAPI artifacts belong in a
separate commit from overlays and templates.

Cron validation can carry empty names and zero timestamps. The overlay uses
`x-go-type` pointer fields so the Go client distinguishes absence from empty or
zero values without marking the schema `nullable`. Because complex validators
skip `x-go-type` pointer fields, the overlay marks them with
`x-kata-require-presence`; the template emits only their nil checks and
delegates all nested validation to the generator.

Request definitions use `json.RawMessage` to retain number spelling and invalid
document shapes. Its optional value field needs both
`x-go-type-skip-optional-pointer` and `x-omitempty`: nil stays missing, while a
nonempty raw `null` value remains explicit null.
