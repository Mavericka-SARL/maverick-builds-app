import js from '@eslint/js'
import globals from 'globals'
import reactHooks from 'eslint-plugin-react-hooks'
import reactRefresh from 'eslint-plugin-react-refresh'
import tseslint from 'typescript-eslint'
import { defineConfig, globalIgnores } from 'eslint/config'

export default defineConfig([
  globalIgnores(['dist']),
  {
    files: ['**/*.{ts,tsx}'],
    extends: [
      js.configs.recommended,
      tseslint.configs.recommended,
      reactHooks.configs.flat.recommended,
      reactRefresh.configs.vite,
    ],
    languageOptions: {
      globals: globals.browser,
    },
    // Security: the places a browser app turns text into code or markup.
    // CodeQL reads this code only once it is public, after it has merged
    // and been deployed; these run on every pull request. A reviewed
    // exception says why, on its own line: // eslint-disable-next-line <rule> -- <why>
    rules: {
      'no-eval': 'error',
      'no-implied-eval': 'error',
      'no-new-func': 'error',
      'no-script-url': 'error',
      'no-restricted-syntax': ['error',
        { selector: "JSXAttribute[name.name='dangerouslySetInnerHTML']", message: 'Markup from a string: render it as React elements, or sanitise it and say why here.' },
        { selector: "AssignmentExpression[left.property.name=/^(innerHTML|outerHTML)$/]", message: 'Markup from a string: build the DOM nodes, or use textContent.' },
        { selector: "CallExpression[callee.property.name='insertAdjacentHTML']", message: 'Markup from a string: build the DOM nodes instead.' },
        { selector: "CallExpression[callee.object.name='document'][callee.property.name=/^(write|writeln)$/]", message: 'document.write takes markup from a string.' },
      ],
    },
  },
])
