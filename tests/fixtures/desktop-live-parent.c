// Test-only witness for a native App Server's process code identity.
#include <CoreFoundation/CoreFoundation.h>
#include <Security/Security.h>
#include <stdio.h>
#include <unistd.h>

int main(int argc, char *argv[]) {
    if (argc != 2) {
        return 64;
    }
    pid_t pid = getppid();
    CFNumberRef parent_id = CFNumberCreate(NULL, kCFNumberIntType, &pid);
    const void *keys[] = { kSecGuestAttributePid };
    const void *values[] = { parent_id };
    CFDictionaryRef attributes = CFDictionaryCreate(NULL, keys, values, 1,
        &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
    SecCodeRef parent = NULL;
    SecRequirementRef pinned_codex = NULL;
    OSStatus status = SecCodeCopyGuestWithAttributes(NULL, attributes, kSecCSDefaultFlags, &parent);
    if (status == errSecSuccess) {
        status = SecRequirementCreateWithString(CFSTR(
            "anchor apple generic and certificate leaf[subject.OU] = \"2DC432GLL2\" and identifier \"codex\""
        ), kSecCSDefaultFlags, &pinned_codex);
    }
    if (status == errSecSuccess) {
        status = SecCodeCheckValidity(parent, kSecCSDefaultFlags, pinned_codex);
    }
    if (pinned_codex != NULL) CFRelease(pinned_codex);
    if (parent != NULL) CFRelease(parent);
    CFRelease(attributes);
    CFRelease(parent_id);
    if (status != errSecSuccess || pid != getppid()) {
        fprintf(stderr, "test witness rejected parent (%d)\n", (int)status);
        return 73;
    }
    execl(argv[1], argv[1], "desktop-probe", (char *)NULL);
    perror("starting the diagnostic");
    return 70;
}
