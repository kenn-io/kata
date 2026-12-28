<script lang="ts">
  // Text whose long paths wrap after a "/" rather than inside a name. A path's
  // leading "/" stays with what follows it.
  let { text }: { text: string } = $props()
</script>

{#each text.split(/(?<=\S\/)/) as part, i (i)}{#if i}<wbr />{/if}{part}{/each}
