import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'

const html = readFileSync(fileURLToPath(new URL('../index.html', import.meta.url)), 'utf-8')

describe('env-config.js', () => {
  // Modules such as utils/mapDefaults read window.__ENV__ while loading. A defer/async/module
  // env-config.js would run after the entry script, silently ignoring the operator's settings.
  it('is a blocking script in <head>', () => {
    const head = html.slice(0, html.indexOf('</head>'))
    expect(head).toContain('<script src="/env-config.js"></script>')
  })
})
