import { Fragment } from 'react';

/**
 * Lightweight inline formatting: `code` spans and **bold** runs.
 */
export function InlineText({ text }: { text: string }) {
   const parts = text.split(/(`[^`]+`|\*\*[^*]+\*\*)/g);

   return (
      <>
         {parts.map((part, index) => {
            if (part.startsWith('`') && part.endsWith('`')) {
               return (
                  <code
                     key={index}
                     className="px-1 py-0.5 rounded bg-accent text-[0.85em] font-mono"
                  >
                     {part.slice(1, -1)}
                  </code>
               );
            }
            if (part.startsWith('**') && part.endsWith('**')) {
               return (
                  <strong key={index} className="font-semibold">
                     {part.slice(2, -2)}
                  </strong>
               );
            }
            return <Fragment key={index}>{part}</Fragment>;
         })}
      </>
   );
}

type ContentBlock = { type: 'paragraph'; text: string } | { type: 'code'; code: string };

export function ContentBlocks({ blocks }: { blocks: ContentBlock[] }) {
   return (
      <div className="break-words text-[15px] leading-7">
         {blocks.map((block, index) => block.type === 'paragraph' ? (
            <p key={index} className="my-3 whitespace-pre-wrap text-foreground/90">
               <InlineText text={block.text} />
            </p>
         ) : (
            <pre key={index} className="my-4 overflow-x-auto rounded-lg border border-border/60 bg-accent/40 p-4 font-mono text-[13px] leading-6">
               <code>{block.code}</code>
            </pre>
         ))}
      </div>
   );
}
