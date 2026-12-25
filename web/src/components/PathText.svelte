<script lang="ts">
  /** Text whose file paths wrap after a separator, not at a hyphen or mid-name. */
  let { text }: { text: string } = $props()

  // The capture keeps the spaces between words as their own pieces.
  let pieces = $derived(
    text.split(/(\s+)/).flatMap((word) => {
      const parts = word.split(/(?<=[^/\\:][/\\])/)
      return parts.length > 1
        ? parts.map((part) => ({ part, path: true }))
        : [{ part: word, path: false }]
    }),
  )
</script>

{#each pieces as { part, path }, index (index)}{#if path}<span>{part}</span
    >{:else}{part}{/if}{/each}

<style>
  /* A part moves to the next line whole, and breaks inside only when it is
     longer than a line. */
  span {
    display: inline-block;
    max-width: 100%;
    overflow-wrap: anywhere;
    vertical-align: top;
  }
</style>
