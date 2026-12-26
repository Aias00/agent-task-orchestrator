import type { MouseEvent } from 'react';
import { useLocale } from '@/locale-provider';
import { Boxes, FolderKanban, Github, Inbox, LogOut, Moon, Sun, Workflow, X } from 'lucide-react';
import { viewTitles, type View } from '@/board-routes';
import { AtoLogo } from '@/components/layout/ato-logo';
import { Button } from '@/components/ui/button';
import { SheetClose } from '@/components/ui/sheet';
import {
   Sidebar, SidebarContent, SidebarGroup, SidebarGroupLabel,
   SidebarHeader, SidebarMenu, SidebarMenuButton, SidebarMenuItem, useSidebar,
} from '@/components/ui/sidebar';

const workspace = [
   { view: 'board', icon: Workflow },
   { view: 'projects', icon: FolderKanban },
   { view: 'standalone', icon: Boxes },
   { view: 'github', icon: Github },
] as const;

export function AppSidebar({ view, onView, dark, toggleTheme, inboxCount, signOutAction }: {
   view: View;
   onView: (view: View) => void;
   dark: boolean;
   toggleTheme: (event?: MouseEvent<HTMLButtonElement>) => void;
   inboxCount?: number | null;
   signOutAction?: string;
}) {
   const { t, formatNumber } = useLocale();
   const { isMobile, setOpenMobile } = useSidebar();
   const themeLabel = dark ? t('lightTheme') : t('darkTheme');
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
                  <AtoLogo className="size-6" />
                  <div className="grid flex-1 text-left text-sm leading-tight">
                     <span className="truncate font-semibold">{t('appTitle')}</span>
                  </div>
               </div>
               <Button type="button" size="icon" variant="ghost" className="size-8"
                  onClick={(event) => toggleTheme(event)} aria-label={themeLabel} title={themeLabel}>
                  <ThemeIcon aria-hidden="true" className="size-4" />
               </Button>
               {signOutAction && <form method="post" action={signOutAction} className="inline-flex">
                  <input type="hidden" name="action" value="logout" />
                  <Button type="submit" size="icon" variant="ghost" className="size-8" aria-label={t('signOut')} title={t('signOut')}>
                     <LogOut aria-hidden="true" className="size-4" />
                  </Button>
               </form>}
               {isMobile && <SheetClose asChild>
                  <Button type="button" size="icon" variant="ghost" className="size-8" aria-label={t('closeSidebar')}>
                     <X aria-hidden="true" className="size-4" />
                  </Button>
               </SheetClose>}
            </div>
         </SidebarHeader>
         <SidebarContent>
            <SidebarGroup className="group-data-[collapsible=icon]:hidden">
               <SidebarMenu>
                  <SidebarMenuItem>
                     <SidebarMenuButton type="button" isActive={view === 'inbox'} aria-current={view === 'inbox' ? 'page' : undefined}
                        onClick={() => open('inbox')}>
                        <Inbox aria-hidden="true" />
                        <span>{t('inbox')}</span>
                        {inboxCount != null && <span className="ml-auto tabular-nums text-muted-foreground"
                           aria-label={t(inboxCount === 1 ? 'inboxOneQuestion' : 'inboxQuestionCount', { count: formatNumber(inboxCount) })}>
                           {formatNumber(inboxCount)}
                        </span>}
                     </SidebarMenuButton>
                  </SidebarMenuItem>
               </SidebarMenu>
            </SidebarGroup>
            <SidebarGroup className="group-data-[collapsible=icon]:hidden">
               <SidebarGroupLabel>{t('workspace')}</SidebarGroupLabel>
               <SidebarMenu>
                  {workspace.map(({ view: id, icon: Icon }) => (
                     <SidebarMenuItem key={id}>
                        <SidebarMenuButton type="button" isActive={view === id} aria-current={view === id ? 'page' : undefined}
                           onClick={() => open(id)}>
                           <Icon aria-hidden="true" />
                           <span>{t(viewTitles[id])}</span>
                        </SidebarMenuButton>
                     </SidebarMenuItem>
                  ))}
               </SidebarMenu>
            </SidebarGroup>
         </SidebarContent>
      </Sidebar>
   );
}
