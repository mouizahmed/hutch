import { defineConfig } from 'astro/config';

export default defineConfig({
  site: 'https://usehutch.dev',
  build: { inlineStylesheets: 'always' },
  trailingSlash: 'always',
});
