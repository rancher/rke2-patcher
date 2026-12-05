package cmd

import (
	"fmt"

	"github.com/rancher/rke2-patcher/internal/policy"
	"github.com/rancher/rke2-patcher/internal/registry"
)

type comparableTag = policy.Tag

// orderedComparableTags takes raw registry tags, parses and sorts them from newest to oldest
func orderedComparableTags(tags []registry.Tag) []string {
	names := make([]string, 0, len(tags))
	for _, tag := range tags {
		names = append(names, tag.Name)
	}
	return policy.OrderTags(names)
}

func parseComparableTag(tagName string) (comparableTag, bool) {
	return policy.ParseTag(tagName)
}

// selectTagsForCVEListing prepares a curated list. Only one previous and all the new tags but ordered
func selectTagsForCVEListing(tags []registry.Tag, currentTag string) ([]string, string) {
	orderedTags := orderedComparableTags(tags)
	if len(orderedTags) == 0 {
		return nil, ""
	}

	currentIndex := -1
	for index, tagName := range orderedTags {
		if tagName == currentTag {
			currentIndex = index
			break
		}
	}

	if currentIndex == -1 {
		return nil, ""
	}

	previousTag := ""
	previousIndex := currentIndex + 1
	if previousIndex < len(orderedTags) {
		previousTag = orderedTags[previousIndex]
	}

	ordered := make([]string, 0, currentIndex+2)
	// newer tags first (already sorted newest-first by orderedComparableTags)
	for index := 0; index < currentIndex; index++ {
		ordered = append(ordered, orderedTags[index])
	}
	ordered = append(ordered, currentTag)
	if previousTag != "" {
		ordered = append(ordered, previousTag)
	}

	return ordered, previousTag
}

// newerTag returns whichever of a and b is the newer tag, treating an empty or unparsable
// argument as absent (so the other one wins). This is what lets the automatic-target floor
// fall back to baseline when there is no lastApplied yet, to lastApplied when the baseline is
// stale relative to it, and to baseline again when the baseline has since moved ahead of a
// lastApplied recorded on an older RKE2 version.
func newerTag(a string, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	aTag, aOk := policy.ParseTag(a)
	bTag, bOk := policy.ParseTag(b)
	if !bOk {
		return a
	}
	if !aOk {
		return b
	}
	if policy.CompareTags(aTag, bTag) > 0 {
		return a
	}
	return b
}

// resolvePatchTargetTag finds the target tag to patch to after going through the different limitations checks (mainly, new minor)
func resolvePatchTargetTag(componentName string, repository string, baseline string, lastApplied string) (string, error) {
	return resolvePatchTargetTagForTarget(componentName, repository, baseline, lastApplied, "")
}

// resolvePatchTargetTagForTarget decides the tag to patch a component to. It only ever reasons
// from declared state - baseline (the tag RKE2's HelmChart currently bundles) and lastApplied
// (the tag the CLI last recorded patching this component to, if any) - never from what is
// actually running on pods, since pods are just an eventually-consistent follower of that
// declared state and may briefly lag behind it (e.g. right after an RKE2 upgrade).
func resolvePatchTargetTagForTarget(componentName string, repository string, baseline string, lastApplied string, requestedTarget string) (string, error) {
	tags, err := registry.ListTags(repository, 200)
	if err != nil {
		return "", fmt.Errorf("failed to list tags: %w", err)
	}
	orderedTags := orderedComparableTags(tags)
	if len(orderedTags) == 0 {
		return "", fmt.Errorf("failed to determine ordered patchable tags")
	}

	var targetTag string
	if requestedTarget == "" {
		floor := newerTag(baseline, lastApplied)

		floorIndex := -1
		for index, tagName := range orderedTags {
			if tagName == floor {
				floorIndex = index
				break
			}
		}
		if floorIndex == -1 {
			return "", fmt.Errorf("refusing to patch: current tag %q not found in latest observed tags", floor)
		}
		if floorIndex == 0 {
			return "", fmt.Errorf("refusing to patch: current tag %q is already the latest", floor)
		}
		targetTag = orderedTags[floorIndex-1]
	} else {
		if lastApplied != "" && requestedTarget == lastApplied {
			return "", fmt.Errorf("refusing to patch: requested target tag %q is already applied", requestedTarget)
		}
		targetTag = requestedTarget
	}

	if lastApplied != "" {
		if err := policy.ValidateNotOlderThanCurrent(lastApplied, targetTag); err != nil {
			return "", err
		}
	}
	if err := policy.ValidateExplicitTarget(componentName, baseline, targetTag, orderedTags); err != nil {
		return "", err
	}

	return targetTag, nil
}
