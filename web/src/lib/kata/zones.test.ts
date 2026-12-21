import { describe, expect, it } from 'vitest'
import { isPortableZoneName } from './zones'

describe('isPortableZoneName', () => {
  it('accepts portable zone shapes', () => {
    for (const name of [
      'UTC',
      'America/New_York',
      'America/Argentina/Buenos_Aires',
      'US/Eastern',
      'Etc/GMT+5',
    ]) {
      expect(isPortableZoneName(name)).toBe(true)
    }
  })
  it('rejects host dependent names', () => {
    for (const name of ['', 'Local', 'EST', 'Japan', 'GMT', 'america/new_york', 'America/']) {
      expect(isPortableZoneName(name)).toBe(false)
    }
  })
})
