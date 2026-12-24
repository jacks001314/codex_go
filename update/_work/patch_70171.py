import io

p = 'appserver/runtime_router.go'
s = io.open(p, encoding='utf-8').read()
old = '''\t// startupModelProviderRoute is the provider route the app server retained
\t// when it started. model/list and background catalog refreshes must keep
\t// validating it against current managed requirements (Rust #46917).
\tstartupModelProviderRoute          threadModelProviderRoute
\tstartupModelProviderRouteSet       bool
\tstartupModelProviderRouteAttempted bool
'''
new = '''\t// startupModelProviderRoute is the provider route the app server retained
\t// when it started. model/list and background catalog refreshes must keep
\t// validating it against current managed requirements (Rust #46917).
\tstartupModelProviderRoute          threadModelProviderRoute
\tstartupModelProviderRouteSet       bool
\tstartupModelProviderRouteAttempted bool
\t// startupModelCatalogJSON is true when the startup configuration supplied
\t// model_catalog_json (Rust #70171: CatalogRequestProcessor holds the
\t// startup Config and reloads the local catalog on connection initialize).
\tstartupModelCatalogJSON bool
'''
assert old in s
s = s.replace(old, new, 1)

old3 = '''\t// Rust #65730: publish the notification opt-outs and the experimental API
\t// setting before anything can emit a targeted registration notification, so
\t// discovery such as the workspace routing update already sees the filters.
\tr.rememberConnectionDeliveryPolicy(connectionID, params.Capabilities)'''
new3 = '''\t// Rust #70171: a long-running daemon can outlive edits to the model_catalog_json
\t// file it loaded at startup, so a connection initialize invalidates the cached
\t// catalog when a local catalog is configured and the next model/list reloads it.
\tif r.startupModelCatalogJSON {
\t\tr.invalidateModelCatalog()
\t}
\t// Rust #65730: publish the notification opt-outs and the experimental API
\t// setting before anything can emit a targeted registration notification, so
\t// discovery such as the workspace routing update already sees the filters.
\tr.rememberConnectionDeliveryPolicy(connectionID, params.Capabilities)'''
assert old3 in s
s = s.replace(old3, new3, 1)
io.open(p, 'w', encoding='utf-8', newline='\n').write(s)

p2 = 'appserver/model_provider_requirements.go'
s2 = io.open(p2, encoding='utf-8').read()
old2 = '''\tr.startupModelProviderRoute = threadModelProviderRoute{providerID: providerID, provider: *provider, chatgptBaseURL: cfg.ChatGPTBaseURL()}
\tr.startupModelProviderRouteSet = true
\tr.rememberStartupModelsCatalogKey(cfg)
}'''
new2 = '''\tr.startupModelProviderRoute = threadModelProviderRoute{providerID: providerID, provider: *provider, chatgptBaseURL: cfg.ChatGPTBaseURL()}
\tr.startupModelProviderRouteSet = true
\tr.startupModelCatalogJSON = stringConfigValue(cfg, "model_catalog_json") != ""
\tr.rememberStartupModelsCatalogKey(cfg)
}'''
assert old2 in s2
s2 = s2.replace(old2, new2, 1)
io.open(p2, 'w', encoding='utf-8', newline='\n').write(s2)
print('patched')
