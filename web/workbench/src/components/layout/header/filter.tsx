import type { Ref } from 'react';
import type { Option } from '@/model/board-model';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';

const all = 'all:';

export function Filter({ label, options, value, onChange, formatLabel, ref }: {
   ref?: Ref<HTMLButtonElement>;
   label: string;
   options: readonly Option[];
   value?: string;
   formatLabel?: (id: string, label: string) => string;
   onChange: (value: string | undefined) => void;
}) {
   const shown = value && !options.some((option) => option.id === value)
      ? [...options, { id: value, label: value }] : options;

   return (
      <Select value={value ? 'option:' + value : all}
         onValueChange={(token) => onChange(token === all ? undefined : token.slice('option:'.length))}>
         <SelectTrigger ref={ref} className="w-auto max-w-48 min-w-20 h-7 bg-background text-xs" aria-label={label}>
            <SelectValue />
         </SelectTrigger>
         <SelectContent>
            <SelectItem value={all}>{label}</SelectItem>
            {shown.map(({ id, label }) => <SelectItem key={id} value={'option:' + id}>{formatLabel ? formatLabel(id, label) : label}</SelectItem>)}
         </SelectContent>
      </Select>
   );
}
