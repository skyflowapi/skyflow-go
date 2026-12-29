package validation_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	. "github.com/skyflowapi/skyflow-go/v2/internal/validation"
	"github.com/skyflowapi/skyflow-go/v2/utils/common"
)

var _ = Describe("Timeout validation", func() {
	const negative = "Timeouts, retry count and retry delays must not be negative."

	DescribeTable("rejects a negative timeout in the client's HttpConfig",
		func(httpConfig common.HttpConfig) {
			err := ValidateHttpConfig(httpConfig)
			Expect(err).ToNot(BeNil())
			Expect(err.GetMessage()).To(ContainSubstring(negative))
		},
		Entry("Timeout", common.HttpConfig{Timeout: -time.Second}),
		Entry("ConnectTimeout", common.HttpConfig{ConnectTimeout: -time.Second}),
		Entry("ReadTimeout", common.HttpConfig{ReadTimeout: -time.Second}),
		Entry("WriteTimeout", common.HttpConfig{WriteTimeout: -time.Second}),
	)

	It("accepts zero and positive timeouts", func() {
		Expect(ValidateHttpConfig(common.HttpConfig{})).To(BeNil())
		Expect(ValidateHttpConfig(common.HttpConfig{Timeout: time.Second, ConnectTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second})).To(BeNil())
	})
})
