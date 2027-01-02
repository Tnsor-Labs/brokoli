import { useQuery } from '@tanstack/react-query'
import { schedulerApi } from '@brokoli/api'
import { keys } from './keys'

/** When something runs, in words: the server reads its schedule and says what it means. */
export function ScheduleWords({ cron, zone = '', manual = 'Runs when started' }: { cron: string | undefined; zone?: string; manual?: string }) {
  const said = useQuery({ queryKey: keys.schedule(cron ?? '', zone), queryFn: () => schedulerApi.preview(cron!, zone), enabled: Boolean(cron), staleTime: Infinity })
  return <span title={cron}>{!cron ? manual : said.data?.valid ? said.data.description : cron}</span>
}
