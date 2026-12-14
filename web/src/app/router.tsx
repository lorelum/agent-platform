import { lazy } from 'react';
import { createHashRouter, NavLink, Navigate, useParams } from 'react-router-dom';
import Login from '../shared/Login';
import { SessionGate } from './Shell';

const Catalog = lazy(() => import('../features/assembly/Catalog'));
const CatalogProfileEditor = lazy(() =>
  import('../features/assembly/Catalog').then((module) => ({ default: module.CatalogProfileEditor })),
);
const Containers = lazy(() => import('../features/environments/Containers'));
const ContainerDetail = lazy(() => import('../features/environments/ContainerDetail'));
const CreateEnvironment = lazy(() => import('../features/environments/CreateEnvironment'));
const Gateway = lazy(() => import('../features/gateway/Gateway'));
const OmpConfigs = lazy(() => import('../features/assembly/OmpConfigs'));
const OmpConfigEditor = lazy(() => import('../features/assembly/OmpConfigEditor'));
const CustomAgents = lazy(() => import('../features/custom-agents/Catalog'));
const CustomAgentEditor = lazy(() => import('../features/custom-agents/ProfileEditor'));
const RuntimeAssets = lazy(() => import('../features/runtime-assets/RuntimeAssets'));
const Skills = lazy(() => import('../features/assembly/Skills'));
const SkillDetail = lazy(() => import('../features/assembly/SkillDetail'));
const ExternalCLI = lazy(() => import('../features/assembly/ExternalCLI'));
const Instructions = lazy(() => import('../features/assembly/Instructions'));
const MCP = lazy(() => import('../features/assembly/MCP'));
const Plugins = lazy(() => import('../features/assembly/Plugins'));
const AccountSettings = lazy(() =>
  import('../features/accounts/Accounts').then((module) => ({ default: module.AccountSettings })),
);
const Users = lazy(() =>
  import('../features/accounts/Accounts').then((module) => ({ default: module.Users })),
);

function EnvironmentRoute() {
  const { id } = useParams();
  return <ContainerDetail key={id} id={id!} />;
}

function CodexRoute() {
  const { id } = useParams();
  return <CatalogProfileEditor key={id} id={id!} />;
}

function OmpRoute() {
  const { id } = useParams();
  return <OmpConfigEditor key={id} id={id!} />;
}

export const router = createHashRouter([
  { path: '/login', element: <Login /> },
  {
    element: <SessionGate />,
    children: [
      { path: '/account', element: <AccountSettings /> },
      { path: '/users', element: <Users /> },
      { index: true, element: <Navigate to="/environments" replace /> },
      { path: '/environments', element: <Containers /> },
      { path: '/environments/new', element: <CreateEnvironment /> },
      { path: '/environments/:id', element: <EnvironmentRoute /> },
      { path: '/agent-config/codex', element: <Catalog /> },
      { path: '/agent-config/codex/:id', element: <CodexRoute /> },
      { path: '/agent-config/omp', element: <OmpConfigs /> },
      { path: '/agent-config/omp/:id', element: <OmpRoute /> },
      { path: '/custom-agents', element: <CustomAgents /> },
      { path: '/custom-agents/new', element: <CustomAgentEditor /> },
      { path: '/custom-agents/p/:id', element: <CustomAgentEditor /> },
      { path: '/skills', element: <Skills /> },
      { path: '/skills/:id', element: <SkillDetail /> },
      { path: '/instructions', element: <Instructions /> },
      { path: '/mcp', element: <MCP /> },
      { path: '/plugins', element: <Plugins /> },
      { path: '/gateway', element: <Gateway /> },
      { path: '/external-cli', element: <ExternalCLI /> },
      { path: '/runtime-assets', element: <RuntimeAssets /> },
      { path: '/execution-environments', element: <RuntimeAssets initialTab="execution" /> },
      {
        path: '*',
        element: (
          <div className="page page-narrow" style={{ paddingTop: 48 }}>
            <h1>页面不存在</h1>
            <p className="muted">你访问的地址不存在或已被移动。</p>
            <div>
              <NavLink className="btn btn-primary" to="/environments">
                返回常驻环境
              </NavLink>
            </div>
          </div>
        ),
      },
    ],
  },
]);
