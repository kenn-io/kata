export function isPortableZoneName(name: string): boolean {
  return name === 'UTC' || /^[A-Z][A-Za-z0-9_+-]*(\/[A-Za-z0-9_+-]+)+$/.test(name)
}
