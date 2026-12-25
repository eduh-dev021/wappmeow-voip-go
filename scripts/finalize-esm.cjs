// Finalizes the ESM build:
// 1. writes dist/esm/package.json ({"type":"module"})
// 2. injects a __dirname shim at the top of every dist/esm/*.js
//    (the sources use CJS-style __dirname; under real ESM it does not exist)
const fs = require('node:fs')
const path = require('node:path')

fs.mkdirSync('dist/esm', { recursive: true })
fs.writeFileSync('dist/esm/package.json', JSON.stringify({ type: 'module' }, null, 4) + '\n')

const SHIM =
    "import { fileURLToPath } from 'node:url';\n" +
    "import { dirname as __pathDirname } from 'node:path';\n" +
    'const __dirname = __pathDirname(fileURLToPath(import.meta.url));\n'

function walk(dir) {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
        const full = path.join(dir, entry.name)
        if (entry.isDirectory()) walk(full)
        else if (entry.name.endsWith('.js')) {
            let src = fs.readFileSync(full, 'utf8')
            if (src.includes('__dirname') && !src.includes('import.meta.url')) {
                src = SHIM + src
                fs.writeFileSync(full, src)
                console.log('shimmed', path.relative(process.cwd(), full))
            }
        }
    }
}
walk('dist/esm')
console.log('esm finalize done')
