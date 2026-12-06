import eslint from '@eslint/js'
import svelte from 'eslint-plugin-svelte'
import tseslint from 'typescript-eslint'
import globals from 'globals'
import svelteConfig from './svelte.config.js'

export default tseslint.config(
  eslint.configs.recommended,
  ...tseslint.configs.recommendedTypeChecked,
  ...svelte.configs.recommended,
  {
    languageOptions: {
      globals: globals.browser,
      parserOptions: {
        // Each linted file belongs to the nearest tsconfig.json: the root one
        // for src, scripts/tsconfig.json, or tests/tsconfig.json.
        projectService: true,
        tsconfigRootDir: import.meta.dirname,
        extraFileExtensions: ['.svelte'],
      },
    },
  },
  {
    files: ['**/*.svelte', '**/*.svelte.ts'],
    languageOptions: {
      parserOptions: {
        parser: tseslint.parser,
        svelteConfig,
      },
    },
  },
  {
    rules: {
      // Async callbacks, default props, and fetch mocks without an await still
      // satisfy Promise-returning contracts and turn throws into rejections.
      '@typescript-eslint/require-await': 'off',
    },
  },
  {
    files: ['**/*.{ts,mts,cts,tsx,svelte}'],
    rules: {
      '@typescript-eslint/no-explicit-any': 'error',
      '@typescript-eslint/no-unsafe-argument': 'error',
      '@typescript-eslint/no-unsafe-assignment': 'error',
      '@typescript-eslint/no-unsafe-call': 'error',
      '@typescript-eslint/no-unsafe-member-access': 'error',
      '@typescript-eslint/no-unsafe-return': 'error',
    },
  },
  {
    // Plain JavaScript has no types to check.
    files: ['**/*.{js,mjs,cjs}'],
    extends: [tseslint.configs.disableTypeChecked],
  },
  {
    files: ['test/**/*.js'],
    languageOptions: {
      globals: {
        Bun: 'readonly',
        URL: 'readonly',
      },
    },
  },
  {
    // Ban wall-clock duration assertions and performance.now() timing loops in unit/browser tests.
    files: ['**/*.{test,spec}.{ts,tsx,js,mjs}'],
    rules: {
      'no-restricted-syntax': [
        'error',
        {
          selector:
            "CallExpression[callee.type='MemberExpression'][callee.property.name=/^toBe(Less|Greater)Than(OrEqual)?$/][callee.object.type='CallExpression'][callee.object.callee.name='expect'] BinaryExpression[operator='-'][left.type='CallExpression'][left.callee.type='MemberExpression'][left.callee.property.name='now'][left.callee.object.name=/^(Date|performance)$/]",
          message:
            'Do not assert wall-clock durations in unit or browser tests; assert deterministic state, markers, or cancellation instead.',
        },
        {
          selector:
            "BinaryExpression[operator='-'][left.type='CallExpression'][left.callee.type='MemberExpression'][left.callee.object.name='performance'][left.callee.property.name='now']",
          message:
            'Do not measure wall-clock elapsed time with performance.now() in unit or browser tests; move benchmarks out of default CI suites.',
        },
      ],
    },
  },
  {
    ignores: ['dist/', 'node_modules/', 'playwright-report/', 'test-results/'],
  },
)
