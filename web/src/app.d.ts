declare module '*.svelte' {
  import type { Component } from 'svelte'

  const component: Component
  export default component
}

// Vite bundles stylesheet side-effect imports such as `import './app.css'`.
declare module '*.css'
