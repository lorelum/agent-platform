import { queryOptions } from '@tanstack/react-query';
import { withNetworkGuard } from '../../api/client';
import { listAllContainers } from '../environments/api';

export const injectionTargets = queryOptions({
  queryKey: ['containers', 'injection-targets'],
  queryFn: () => withNetworkGuard(listAllContainers),
});
