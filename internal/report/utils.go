package report

import (
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func storageClassNames(r *core.Report) []string {
	var names []string
	for _, storageClass := range r.Environment.Platform.StorageClasses {
		if storageClass.UnderTest && storageClass.Name != "" {
			names = append(names, storageClass.Name)
		}
	}
	for _, selection := range r.StorageSelections {
		if selection.StorageClass != "" {
			names = append(names, selection.StorageClass)
		}
	}
	return sortedUnique(names)
}

func sortedUnique(values []string) []string {
	values = slices.Clone(values)
	values = slices.DeleteFunc(values, func(value string) bool { return value == "" })
	slices.Sort(values)
	return slices.Compact(values)
}
