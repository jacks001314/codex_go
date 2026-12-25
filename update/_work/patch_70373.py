import sys
sys.path.insert(0, 'update/_work')
from patchlib import replace_once

replace_once(
    'app/config_server_discovery.go',
    'const configServerOAuthDiscoveryTimeout = 5 * time.Second\n',
    'const configServerOAuthDiscoveryTimeout = 5 * time.Second\n'
    '\n'
    '// errConfigServerOAuthDiscoveryTimeout mirrors Rust io::ErrorKind::TimedOut for\n'
    '// discovery so the bundle loader can report CloudConfigBundleLoadErrorCode::Timeout\n'
    '// (Rust #70373) instead of classifying every discovery failure as Internal.\n'
    'var errConfigServerOAuthDiscoveryTimeout = errors.New("OAuth discovery timed out")\n',
)

replace_once(
    'app/config_server_discovery.go',
    '\t\tif errors.Is(discoveryCtx.Err(), context.DeadlineExceeded) {\n'
    '\t\t\treturn nil, errors.New("OAuth discovery timed out")\n'
    '\t\t}\n',
    '\t\tif errors.Is(discoveryCtx.Err(), context.DeadlineExceeded) {\n'
    '\t\t\treturn nil, errConfigServerOAuthDiscoveryTimeout\n'
    '\t\t}\n',
)

replace_once(
    'app/config_server_bundle.go',
    '\tresolved, err := resolveConfigServerOAuthForConfig(ctx, server, configServerHTTPClient(bootstrap, client), &policy, bootstrap)\n'
    '\tif err != nil {\n'
    '\t\treturn nil, err\n'
    '\t}\n'
    '\treturn configServerBundleLoaderForResolved(ctx, codexHome, bootstrap, resolved, store, client)\n'
    '}\n',
    '\tresolved, err := resolveConfigServerOAuthForConfig(ctx, server, configServerHTTPClient(bootstrap, client), &policy, bootstrap)\n'
    '\tif err != nil {\n'
    '\t\treturn nil, configServerDiscoveryLoadError(err)\n'
    '\t}\n'
    '\treturn configServerBundleLoaderForResolved(ctx, codexHome, bootstrap, resolved, store, client)\n'
    '}\n'
    '\n'
    '// configServerDiscoveryLoadError mirrors Rust #70373 create_config_server_service:\n'
    '// a discovery timeout becomes CloudConfigBundleLoadErrorCode::Timeout and every\n'
    '// other discovery failure stays Internal.\n'
    'func configServerDiscoveryLoadError(err error) error {\n'
    '\tcode := config.CloudConfigLoadInternal\n'
    '\tif errors.Is(err, errConfigServerOAuthDiscoveryTimeout) || errors.Is(err, context.DeadlineExceeded) {\n'
    '\t\tcode = config.CloudConfigLoadTimeout\n'
    '\t}\n'
    '\treturn config.NewCloudConfigLoadError(code, nil, err.Error())\n'
    '}\n',
)
print("patched")
