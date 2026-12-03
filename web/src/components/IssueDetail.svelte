<script lang="ts">
  import { Button } from '@kenn-io/kit-ui'
  import IssueEditor from './IssueEditor.svelte'
  import type { IssueEditorProps } from './issueEditorProps'

  interface Props extends IssueEditorProps {
    returnComment?: { issueUID: string; commentUID: string } | undefined
  }

  let props: Props = $props()
</script>

{#if props.returnComment && props.onSelectIssue}
  <Button
    size="sm"
    label="Return to original comment"
    onclick={() =>
      props.onSelectIssue?.({
        uid: props.returnComment!.issueUID,
        commentUID: props.returnComment!.commentUID,
      })}
  />
{/if}
<IssueEditor {...props} />
