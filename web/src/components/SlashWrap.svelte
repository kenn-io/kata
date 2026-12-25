<script lang="ts">
  // Text whose long paths wrap after a "/" rather than inside a name.
  let { text }: { text: string } = $props()
</script>

{#each text.split('/') as part, i (i)}{#if i}/<wbr />{/if}{part}{/each}
