import { Boxes, FolderKanban, Inbox, Layers3, Moon, Sun, Workflow } from 'lucide-react';
import type { View } from '@/board-routes';
import { Button } from '@/components/ui/button';
import {
   Sidebar, SidebarContent, SidebarGroup, SidebarGroupLabel,
   SidebarHeader, SidebarMenu, SidebarMenuButton, SidebarMenuItem, useSidebar,
} from '@/components/ui/sidebar';

const workspace = [
   { view: 'board', title: '执行任务', icon: Workflow },
   { view: 'projects', title: '项目', icon: FolderKanban },
   { view: 'standalone', title: '独立任务', icon: Boxes },
] as const;

export function AppSidebar({ view, onView, dark, toggleTheme, inboxCount }: {
   view: View;
   onView: (view: View) => void;
   dark: boolean;
   toggleTheme: () => void;
   inboxCount?: number | null;
}) {
   const { setOpenMobile } = useSidebar();
   const themeLabel = dark ? '浅色主题' : '深色主题';
   const ThemeIcon = dark ? Sun : Moon;

   function open(id: View) {
      onView(id);
      setOpenMobile(false);
   }

   return (
      <Sidebar collapsible="offcanvas">
         <SidebarHeader>
            <div className="flex w-full items-center gap-1 pt-2">
               <div className="flex h-8 min-w-0 flex-1 items-center gap-2 p-1">
                  <div className="flex aspect-square size-6 shrink-0 items-center justify-center rounded bg-indigo-600 text-white">
                     <Layers3 aria-hidden="true" className="size-4" />
                  </div>
                  <div className="grid flex-1 text-left text-sm leading-tight">
                     <span className="truncate font-semibold">ATO 执行工作台</span>
                  </div>
               </div>
               <Button type="button" size="icon" variant="ghost" className="size-8"
                  onClick={toggleTheme} aria-label={themeLabel} title={themeLabel}>
                  <ThemeIcon aria-hidden="true" className="size-4" />
               </Button>
            </div>
         </SidebarHeader>
         <SidebarContent>
            <SidebarGroup className="group-data-[collapsible=icon]:hidden">
               <SidebarMenu>
                  <SidebarMenuItem>
                     <SidebarMenuButton type="button" isActive={view === 'inbox'} aria-current={view === 'inbox' ? 'page' : undefined}
                        onClick={() => open('inbox')}>
                        <Inbox aria-hidden="true" />
                        <span>待我处理</span>
                        {inboxCount != null && <span aria-label={inboxCount + ' 个当前问题'} className="ml-auto tabular-nums text-muted-foreground">{inboxCount}</span>}
                     </SidebarMenuButton>
                  </SidebarMenuItem>
               </SidebarMenu>
            </SidebarGroup>
            <SidebarGroup className="group-data-[collapsible=icon]:hidden">
               <SidebarGroupLabel>工作空间</SidebarGroupLabel>
               <SidebarMenu>
                  {workspace.map(({ view: id, title, icon: Icon }) => (
                     <SidebarMenuItem key={id}>
                        <SidebarMenuButton type="button" isActive={view === id} aria-current={view === id ? 'page' : undefined}
                           onClick={() => open(id)}>
                           <Icon aria-hidden="true" />
                           <span>{title}</span>
                        </SidebarMenuButton>
                     </SidebarMenuItem>
                  ))}
               </SidebarMenu>
            </SidebarGroup>
         </SidebarContent>
      </Sidebar>
   );
}
