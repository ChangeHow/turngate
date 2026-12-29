import { copyFile, writeFile } from 'node:fs/promises';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import OpenAI from '@lobehub/icons/es/OpenAI/components/Mono.js';
import ZAI from '@lobehub/icons/es/ZAI/components/Mono.js';
import DeepSeek from '@lobehub/icons/es/DeepSeek/components/Color.js';

// Keep LobeHub's React 19 renderer separate from the page's React 18 build.
const components = { gpt: OpenAI, glm: ZAI, deepseek: DeepSeek };
const icons = Object.fromEntries(Object.entries(components).map(([vendor, Icon]) => [
  vendor, renderToStaticMarkup(createElement(Icon, { 'aria-hidden': true, focusable: 'false' })),
]));
await writeFile(new URL('icons.json', import.meta.url), `${JSON.stringify(icons, null, 2)}\n`);
await copyFile(new URL('LICENSE', import.meta.resolve('@lobehub/icons/package.json')), new URL('LICENSE', import.meta.url));
