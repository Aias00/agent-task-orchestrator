import { Boxes, FolderKanban, Inbox, Layers3, Moon, Sun, Workflow } from 'lucide-react';
import type { View } from '@/board-routes';
import {
   Sidebar, SidebarContent, SidebarFooter, SidebarGroup, SidebarGroupLabel,
   SidebarHeader, SidebarMenu, SidebarMenuButton, SidebarMenuItem, useSidebar,
} from '@/components/ui/sidebar';

const items = [
   { view: 'board', title: '执行任务', icon: Workflow },
   { view: 'projects', title: '项目', icon: FolderKanban },
   { view: 'standalone', title: '独立任务', icon: Boxes },
   { view: 'inbox', title: '待我处理', icon: Inbox },
] as const;

export function AppSidebar({ view, onView, dark, toggleTheme, inboxCount }: {
   view: View;
   onView: (view: View) => void;
   dark: boolean;
   toggleTheme: () => void;
   inboxCount?: number | null;
}) {
   const { setOpenMobile } = useSidebar();
   return (
      <Sidebar collapsible="offcanvas">
         <SidebarHeader>
            <div className="flex items-center gap-2.5 p-2 text-sm font-semibold">
               <div className="grid size-7 place-items-center rounded-md bg-indigo-600 text-white">
                  <Layers3 aria-hidden="true" className="size-4" />
               </div>
               ATO 执行工作台
            </div>
         </SidebarHeader>
         <SidebarContent>
            <SidebarGroup>
               <SidebarGroupLabel>工作空间</SidebarGroupLabel>
               <SidebarMenu>
                  {items.map(({ view: id, title, icon: Icon }) => (
                     <SidebarMenuItem key={id}>
                        <SidebarMenuButton type="button" isActive={view === id} aria-current={view === id ? 'page' : undefined}
                           onClick={() => { onView(id); setOpenMobile(false); }}>
                           <Icon aria-hidden="true" />
                           <span>{title}</span>
                           {id === 'inbox' && inboxCount != null && (
                              <span aria-label={inboxCount + ' 个当前问题'} className="ml-auto tabular-nums">{inboxCount}</span>
                           )}
                        </SidebarMenuButton>
                     </SidebarMenuItem>
                  ))}
               </SidebarMenu>
            </SidebarGroup>
         </SidebarContent>
         <SidebarFooter>
            <SidebarMenu>
               <SidebarMenuItem>
                  <SidebarMenuButton type="button" onClick={toggleTheme}>
                     {dark ? <Sun aria-hidden="true" /> : <Moon aria-hidden="true" />}
                     <span>{dark ? '浅色主题' : '深色主题'}</span>
                  </SidebarMenuButton>
               </SidebarMenuItem>
            </SidebarMenu>
         </SidebarFooter>
      </Sidebar>
   );
}
