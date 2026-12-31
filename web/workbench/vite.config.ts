import { fileURLToPath } from 'node:url';
import tailwindcss from '@tailwindcss/vite';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

export default defineConfig({
   base: './',
   plugins: [react(), tailwindcss()],
   resolve: { alias: { '@': fileURLToPath(new URL('./src', import.meta.url)) } },
   build: {
      outDir: 'release',
      manifest: true,
      cssCodeSplit: false,
      assetsInlineLimit: 0,
      license: { fileName: 'THIRD-PARTY.md' },
      rollupOptions: {
         output: {
            manualChunks(id) {
               if (id.includes('node_modules')) return 'vendor';
            },
         },
      },
   },
});
