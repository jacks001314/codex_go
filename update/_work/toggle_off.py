import io
p='appserver/runtime_router.go'
s=io.open(p,encoding='utf-8').read()
s=s.replace('''	if r.startupModelCatalogJSON {
		r.invalidateModelCatalog()
	}
''','''	if false && r.startupModelCatalogJSON {
		r.invalidateModelCatalog()
	}
''',1)
io.open(p,'w',encoding='utf-8',newline='\n').write(s)
