	ko.Spec.MemoryStrategies = sdkStrategiesToMemoryStrategyInputs(resp.Memory.Strategies)
	tags, err := rm.getTags(ctx, string(*ko.Status.ACKResourceMetadata.ARN))
	if err != nil {
		return nil, err
	}
	ko.Spec.Tags = tags
	resourcePolicy, err := rm.getResourcePolicy(ctx, string(*ko.Status.ACKResourceMetadata.ARN))
	if err != nil {
		return nil, err
	}
	ko.Spec.ResourcePolicy = observedResourcePolicy(
		r.ko.Spec.ResourcePolicy, resourcePolicy, string(*ko.Status.ACKResourceMetadata.ARN),
	)
