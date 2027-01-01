export { supportsKataAPISchema } from './compatibility.js'
export { authorInitial, authorName } from './authorName.js'
export { checklistItems } from './checklist.js'
export { default as CommentRelations } from './components/CommentRelations.svelte'
export { default as CreationAttribution } from './components/CreationAttribution.svelte'
export { default as IssueAttachments } from './components/IssueAttachments.svelte'
export { default as IssueDetail } from './IssueDetail.svelte'
export { creationFor, projectIssueDetail } from './projectIssueDetail.js'
export type {
  KataChecklistItem,
  KataCreationAttributionModel,
  KataCreationAttributionWire,
  KataCommentLink,
  KataReplyKind,
  KataIssueDetailModel,
  KataIssueDetailProps,
  KataIssueDetailWire,
  KataIssueHostAction,
  KataIssueReferenceModel,
  KataIssueReferenceWire,
  KataIssueWire,
} from './types.js'
