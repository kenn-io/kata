import { expect, type Locator } from '@playwright/test'

export async function expectCommandToFitText(command: Locator): Promise<void> {
  const dimensions = await command.evaluate((element) => {
    const box = element.parentElement!
    const text = element.querySelector('code')!
    const icon = element.querySelector('[aria-hidden="true"]')!
    const range = document.createRange()
    range.selectNodeContents(text)
    const rowStyle = getComputedStyle(element)
    const boxStyle = getComputedStyle(box)
    return {
      actual: box.getBoundingClientRect().width,
      expected:
        range.getBoundingClientRect().width +
        icon.getBoundingClientRect().width +
        parseFloat(rowStyle.columnGap) +
        parseFloat(rowStyle.paddingLeft) +
        parseFloat(rowStyle.paddingRight) +
        parseFloat(boxStyle.borderLeftWidth) +
        parseFloat(boxStyle.borderRightWidth),
    }
  })
  expect(dimensions.actual).toBeCloseTo(dimensions.expected, 0)
}
