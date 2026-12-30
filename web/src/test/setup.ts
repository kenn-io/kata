import { beforeEach } from 'vitest'

import '../../../scripts/test/resize-observer'

// jsdom has no layout or intersection notifications. Tests that exercise
// scrolling supply their own observer callbacks, as in IssueCollection.test.ts.
class TestIntersectionObserver implements IntersectionObserver {
  readonly root = null
  readonly rootMargin = '0px'
  readonly thresholds = [0]

  observe(): void {}
  unobserve(): void {}
  disconnect(): void {}
  takeRecords(): IntersectionObserverEntry[] {
    return []
  }
}

Object.defineProperty(globalThis, 'IntersectionObserver', {
  configurable: true,
  value: TestIntersectionObserver,
})

class MemoryStorage implements Storage {
  readonly #values = new Map<string, string>()

  get length(): number {
    return this.#values.size
  }

  clear(): void {
    for (const key of this.#values.keys()) this.removeItem(key)
  }

  getItem(key: string): string | null {
    return this.#values.get(key) ?? null
  }

  key(index: number): string | null {
    return [...this.#values.keys()][index] ?? null
  }

  removeItem(key: string): void {
    this.#values.delete(key)
    Reflect.deleteProperty(this, key)
  }

  setItem(key: string, value: string): void {
    this.#values.set(key, value)
    Object.defineProperty(this, key, { configurable: true, enumerable: true, value })
  }
}

const storage = new MemoryStorage()
Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: storage })
Object.defineProperty(window, 'localStorage', { configurable: true, value: storage })
// Unsaved-draft text lives in sessionStorage; one test's drafts never reach the next.
beforeEach(() => sessionStorage.clear())

Object.defineProperty(Element.prototype, 'scrollIntoView', {
  configurable: true,
  value: () => undefined,
})

// Svelte window reactivity reads matchMedia while component modules load.
Object.defineProperty(window, 'matchMedia', {
  configurable: true,
  value: (media: string): MediaQueryList => ({
    matches: false,
    media,
    onchange: null,
    addEventListener() {},
    removeEventListener() {},
    addListener() {},
    removeListener() {},
    dispatchEvent: () => true,
  }),
})
