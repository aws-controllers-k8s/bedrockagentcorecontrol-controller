	if err := rm.readRuntimeTags(ctx, ko); err != nil {
		return nil, err
	}
	normalizeFilesystemConfigurations(ko, r.ko)
