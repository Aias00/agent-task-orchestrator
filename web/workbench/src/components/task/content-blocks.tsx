type ContentBlock = { type: 'code'; code: string };

export function ContentBlocks({ blocks }: { blocks: ContentBlock[] }) {
   return (
      <div className="break-words text-[15px] leading-7">
         {blocks.map((block, index) => (
            <pre key={index} className="my-4 overflow-x-auto rounded-lg border border-border/60 bg-accent/40 p-4 font-mono text-[13px] leading-6">
               <code>{block.code}</code>
            </pre>
         ))}
      </div>
   );
}
