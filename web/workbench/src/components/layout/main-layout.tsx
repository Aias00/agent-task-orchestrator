import type { ReactNode } from 'react';
import { SidebarProvider } from '@/components/ui/sidebar';

interface MainLayoutProps {
   children: ReactNode;
   header: ReactNode;
   sidebar: ReactNode;
}

export default function MainLayout({ children, header, sidebar }: MainLayoutProps) {
   return (
      <SidebarProvider>
         {sidebar}
         <div className="h-svh min-w-0 overflow-hidden lg:p-2 w-full">
            <main className="lg:border lg:rounded-md overflow-hidden flex flex-col bg-container h-full w-full">
               {header}
               <div id="workbench-content" className="min-h-0 flex-1 w-full overflow-hidden">{children}</div>
            </main>
         </div>
      </SidebarProvider>
   );
}
