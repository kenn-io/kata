import type { Locator } from '@playwright/test'

export async function commandWidthExcess(command: Locator): Promise<number> {
  return command.evaluate((element) => {
    const text = element.querySelector('code')!
    const slot = element.querySelector('.kit-copy-command__status')!
    const range = document.createRange()
    range.selectNodeContents(text)
    const style = getComputedStyle(element)
    return (
      element.getBoundingClientRect().width -
      range.getBoundingClientRect().width -
      slot.getBoundingClientRect().width -
      parseFloat(style.columnGap) -
      parseFloat(style.paddingLeft) -
      parseFloat(style.paddingRight)
    )
  })
}
