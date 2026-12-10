	if delta.DifferentAt("Spec.Tags") {
		err := rm.syncTags(
			ctx, desired, latest,
		)
		if err != nil {
			return nil, err
		}
	}
	if delta.DifferentAt("Spec.ResourcePolicy") {
		// The generated ACTIVE check below only runs after this hook, so gate
		// the resource policy write here: only attach it once the Memory is ACTIVE.
		if latest.ko.Status.Status == nil || *latest.ko.Status.Status != "ACTIVE" {
			return nil, ackrequeue.NeededAfter(
				fmt.Errorf("memory is not ACTIVE, cannot sync resource policy yet"),
				time.Duration(30)*time.Second,
			)
		}
		err := rm.syncResourcePolicy(
			ctx, desired, latest,
		)
		if err != nil {
			return nil, err
		}
	}
	if !delta.DifferentExcept("Spec.Tags", "Spec.ResourcePolicy") {
		return desired, nil
	}
