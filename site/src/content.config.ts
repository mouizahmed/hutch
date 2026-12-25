import { defineCollection } from 'astro:content';
import { glob } from 'astro/loaders';
import { z } from 'astro/zod';

// The guides are the repository's own docs/, read at build time.
const docs = defineCollection({
  loader: glob({ pattern: '**/*.md', base: '../docs', generateId: ({ entry }) => entry.replace(/\.md$/, '') }),
  schema: z.object({ title: z.string(), description: z.string() }),
});

export const collections = { docs };
