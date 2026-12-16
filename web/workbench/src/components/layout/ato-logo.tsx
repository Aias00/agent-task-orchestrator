import markup from '../../../../../docs/assets/logo.svg?raw';
import { cn } from '@/lib/utils';

export function AtoLogo({ className }: { className?: string }) {
   // Inline the checked-in source so the board can use it under the existing CSP and asset manifest.
   return <span aria-hidden="true" className={cn('inline-flex shrink-0 dark:invert [&>svg]:size-full', className)}
      dangerouslySetInnerHTML={{ __html: markup }} />;
}
