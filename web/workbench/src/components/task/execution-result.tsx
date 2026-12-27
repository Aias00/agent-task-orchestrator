import { useLocale } from '@/i18n/locale-provider';
import type { ExecutionResult } from '@/data/task-data';

export function ExecutionResultPanel({ result, running }: { result?: ExecutionResult; running?: boolean }) {
   const { locale } = useLocale();
   const zh = locale === 'zh-CN';
   const label = (cn: string, en: string) => zh ? cn : en;
   const missing = label('未提供', 'Not provided');
   const states: Record<string, string> = { passed: '通过', failed: '失败', skipped: '跳过', error: '错误', invalidated: '已失效' };

   return (
      <section className="mt-8 min-w-0 border-t border-border/60 pt-4 text-sm break-words" aria-label={label('执行结果', 'Execution result')}>
         <h2 className="font-medium">{label('执行结果', 'Execution result')}</h2>
         <p className="my-2 text-xs text-muted-foreground">
            {label('智能体自述不代表验收通过。', 'Agent reports do not establish acceptance.')}
         </p>
         {!result ? (
            <p>{running ? label('运行中，结果尚未提供', 'Running; result not yet available') : missing}</p>
         ) : (
            <dl className="space-y-4">
               <div>
                  <dt className="font-medium">{label('完成内容 · 智能体自述', 'Completed work · agent report')}</dt>
                  <dd className="mt-1 whitespace-pre-wrap">{result.summary || missing}</dd>
               </div>
               <div>
                  <dt className="font-medium">{label('修改文件 · 宿主快照差异', 'Changed files · host snapshot diff')}</dt>
                  <dd className="mt-1">
                     {!result.files_known && <p>{missing}</p>}
                     {!!result.files?.length && (
                        <details>
                           <summary>{label('查看文件', 'View files')} ({result.files.length})</summary>
                           <div className="mt-2 max-h-60 overflow-auto font-mono text-xs">
                              {result.files.map((file, i) => <p key={i}>{file}</p>)}
                           </div>
                        </details>
                     )}
                     {result.files_known && !result.files?.length && result.omitted === 0 && (
                        <p>{label('快照差异为空', 'Snapshot diff is empty')}</p>
                     )}
                     {result.omitted > 0 && <p>{label('已省略条目', 'Omitted entries')}: {result.omitted}</p>}
                  </dd>
               </div>
               <div>
                  <dt className="font-medium">{label('检查结果 · 宿主检查记录', 'Check results · host receipts')}</dt>
                  <dd className="mt-1">
                     {result.checks?.length ? result.checks.map((state, i) => (
                        <p key={i}>{i + 1}. {zh ? states[state] || state : state}</p>
                     )) : missing}
                     {(result.checks_omitted ?? 0) > 0 && (
                        <p>{label('检查记录已截断，不能据此判断全部通过', 'Check records truncated; overall success is unknown')}: {result.checks_omitted}</p>
                     )}
                  </dd>
               </div>
               <div>
                  <dt className="font-medium">{label('遗留问题 · 审查残余风险', 'Remaining issues · review residual risks')}</dt>
                  <dd className="mt-1">
                     {result.risks?.length ? result.risks.map((risk, i) => (
                        <p className="whitespace-pre-wrap" key={i}>{risk}</p>
                     )) : missing}
                     {(result.risks_omitted ?? 0) > 0 && <p>{label('已省略风险', 'Omitted risks')}: {result.risks_omitted}</p>}
                  </dd>
               </div>
               <div className="text-xs text-muted-foreground">
                  <dt className="sr-only">{label('证据绑定', 'Evidence binding')}</dt>
                  <dd>
                     <details>
                        <summary>{label('证据绑定', 'Evidence binding')} · {result.run_id.slice(0, 12)} · {result.attempt}</summary>
                        <p>{result.run_id}</p>
                        <p>{result.product_id}</p>
                        {result.base && <p>{label('差异基准', 'Diff base')}: {result.base}</p>}
                     </details>
                  </dd>
               </div>
            </dl>
         )}
      </section>
   );
}
