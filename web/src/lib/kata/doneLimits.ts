// Page sizes for closed issues. These live apart from
// board.ts, which imports the Svelte UI package, so the snapshot state can use
// them without pulling Svelte components into code that runs under Node.

/** Closed issues the Closed column loads at a time. */
export const defaultDoneLimit = 30
export const logbookPageSize = 100
/** The most closed issues one snapshot returns (the API's closed_limit maximum). */
export const maxDoneLimit = 1000
